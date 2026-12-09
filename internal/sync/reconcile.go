package sync

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"qi/internal/config"
	"qi/internal/domain"
	"qi/internal/index"
	"qi/internal/vault"
)

// maxRetries bounds how many times a single Reconcile re-gathers and retries
// after a TOCTOU abort (ErrConcurrentModification) before giving up on a file.
const maxRetries = 3

// Report summarizes a reconcile for the command layer.
type Report struct {
	// Files maps an absolute file path to the change applied to it.
	Files map[string]FileChange
	// Conflicts lists ids kept as keep-both with a #sync-conflict tag.
	Conflicts []Conflict
	// Skipped lists files abandoned after repeated TOCTOU aborts.
	Skipped []string
	// DryRun indicates no files were written and base was not committed.
	DryRun bool
}

// FileChange counts the line-level delta written to a file (relative to what
// was on disk at gather), for human-readable reporting.
type FileChange struct {
	Path    string
	Added   int
	Removed int
	Total   int // total task lines after the write
}

// Indexer is the subset of *index.Indexer that Reconcile needs. Declared as an
// interface so tests can inject a real temp-backed indexer (or a fake).
type Indexer interface {
	LoadSyncState() (map[string]index.SyncBase, error)
	CommitSyncState(upserts []index.SyncBase, deletes []string) error
}

// fileState is a canon/projection file read at gather: its absolute path,
// whether it existed, the mtime captured when read (zero when absent), and
// the tasks parsed from it.
type fileState struct {
	path   string
	exists bool // false: the file was absent at gather (mtime zero, no tasks)
	mtime  time.Time
	tasks  []domain.Task
}

// Reconcile runs one global bidirectional sync. On TOCTOU abort it re-gathers
// and retries up to maxRetries; a file that keeps racing is reported in
// Report.Skipped and left untouched. When dryRun is true it computes and reports
// the plan without writing files or committing base.
func Reconcile(cfg config.Config, idx Indexer, dryRun bool) (Report, error) {
	tasksDir := filepath.Dir(cfg.TaskFilePath)

	for attempt := 0; ; attempt++ {
		rep, retry, err := reconcileOnce(cfg, idx, tasksDir, dryRun)
		if err != nil {
			return Report{}, err
		}
		if !retry {
			return rep, nil
		}
		if attempt+1 >= maxRetries {
			// Give up: report the racing files as skipped. reconcileOnce already
			// wrote what it could before the abort; surface the abort target.
			rep.DryRun = dryRun
			return rep, nil
		}
	}
}

// reconcileOnce performs a single gather->decide->render->write->commit pass.
// It returns retry=true (with a partial Report listing the racing file in
// Skipped) when a write hit ErrConcurrentModification and the caller should
// re-gather. Writes that succeeded before the abort are durable; base is only
// committed when no abort occurred, so a mid-pass abort leaves base stale and
// the retry re-derives identical decisions.
func reconcileOnce(cfg config.Config, idx Indexer, tasksDir string, dryRun bool) (Report, bool, error) {
	// --- GATHER ---
	canonFiles, err := gatherCanonFiles(tasksDir)
	if err != nil {
		return Report{}, false, err
	}
	projFiles, err := gatherProjectionFiles(cfg.Projects)
	if err != nil {
		return Report{}, false, err
	}

	canon := make(map[string]domain.Task)
	for _, fs := range canonFiles {
		for _, t := range fs.tasks {
			canon[t.ID] = t
		}
	}

	// proj: id->task, project forced to the owning vault; id-less lines minted.
	proj := make(map[string]domain.Task)
	for _, pv := range cfg.Projects {
		fs := projFiles[pv.File]
		for _, t := range fs.tasks {
			if t.ID == "" {
				t.ID = vault.MintID()
			}
			t = forceProject(t, pv.Project)
			proj[t.ID] = t
		}
	}

	base, err := idx.LoadSyncState()
	if err != nil {
		return Report{}, false, fmt.Errorf("load sync state: %w", err)
	}
	if err := requireSyncedProjectionFiles(cfg.Projects, projFiles, canon, proj, base); err != nil {
		return Report{}, false, err
	}

	syncedProjects := make(map[string]struct{}, len(cfg.Projects))
	for _, pv := range cfg.Projects {
		syncedProjects[pv.Project] = struct{}{}
	}

	// --- DECIDE ---
	plan := Decide(canon, proj, base, syncedProjects)

	// --- RENDER --- map plan per-project sets onto concrete files.
	canonByPath, projByPath := renderTargets(cfg, tasksDir, canonFiles, projFiles, plan)

	rep := Report{
		Files:     make(map[string]FileChange),
		Conflicts: plan.Conflicts,
		DryRun:    dryRun,
	}

	// Build the union of every file we read or want to write, so an emptied file
	// gets rewritten to empty too. Each entry pairs desired content with the
	// gather mtime for the TOCTOU guard.
	type writeTarget struct {
		path    string
		mtime   time.Time
		content []byte
		added   int
		removed int
		total   int
	}
	known := make(map[string]writeTarget)

	addTarget := func(path string, gatherMtime time.Time, prior []domain.Task, desired []domain.Task) error {
		content, total := renderFile(prior, desired)
		added, removed := lineDelta(prior, desired)
		known[path] = writeTarget{
			path:    path,
			mtime:   gatherMtime,
			content: content,
			added:   added,
			removed: removed,
			total:   total,
		}
		return nil
	}

	// Canon files: union of files read and projects with desired canon tasks.
	for path, fs := range canonFiles {
		desired := canonByPath[path]
		if err := addTarget(path, fs.mtime, fs.tasks, desired); err != nil {
			return Report{}, false, err
		}
	}
	for path, desired := range canonByPath {
		if _, seen := known[path]; seen {
			continue
		}
		// New canon file (project had no file yet). mtime zero -> guard expects absent.
		if err := addTarget(path, time.Time{}, nil, desired); err != nil {
			return Report{}, false, err
		}
	}

	// Projection files.
	for path, fs := range projFiles {
		desired := projByPath[path]
		if err := addTarget(path, fs.mtime, fs.tasks, desired); err != nil {
			return Report{}, false, err
		}
	}
	for path, desired := range projByPath {
		if _, seen := known[path]; seen {
			continue
		}
		if err := addTarget(path, time.Time{}, nil, desired); err != nil {
			return Report{}, false, err
		}
	}

	if dryRun {
		for path, wt := range known {
			if wt.added == 0 && wt.removed == 0 {
				continue
			}
			rep.Files[path] = FileChange{Path: path, Added: wt.added, Removed: wt.removed, Total: wt.total}
		}
		return rep, false, nil
	}

	// --- WRITE (TOCTOU-guarded) --- deterministic path order for stable retries.
	paths := make([]string, 0, len(known))
	for p := range known {
		paths = append(paths, p)
	}
	sort.Strings(paths)

	for _, p := range paths {
		wt := known[p]
		// Skip writing a file that is byte-identical to disk: avoids needless
		// mtime churn and keeps idempotency cheap.
		if !needsWrite(p, wt.content) {
			continue
		}
		if err := vault.WriteGuarded(p, wt.content, wt.mtime); err != nil {
			if err == vault.ErrConcurrentModification {
				// ABORT the whole pass; report the racing file and retry from gather.
				// Base is intentionally NOT committed -> next pass self-heals.
				return Report{Files: rep.Files, Conflicts: rep.Conflicts, Skipped: []string{p}, DryRun: false}, true, nil
			}
			return Report{}, false, fmt.Errorf("write %s: %w", p, err)
		}
		rep.Files[p] = FileChange{Path: p, Added: wt.added, Removed: wt.removed, Total: wt.total}
	}

	// --- COMMIT BASE LAST --- only after every file write succeeded.
	if err := idx.CommitSyncState(plan.BaseUpserts, plan.BaseDeletes); err != nil {
		return Report{}, false, fmt.Errorf("commit sync state: %w", err)
	}

	return rep, false, nil
}

// forceProject sets t.Project to project, ensuring project is its first tag so a
// re-format routes it to the right vault. ID-less projection lines that lacked
// the project tag (the projection file is named for the project, lines need not
// repeat it) thus become owned by that vault.
func forceProject(t domain.Task, project string) domain.Task {
	t.Project = project
	// Ensure the project tag is present and first.
	tags := make([]string, 0, len(t.Tags)+1)
	tags = append(tags, project)
	for _, tg := range t.Tags {
		if tg == project {
			continue
		}
		tags = append(tags, tg)
	}
	t.Tags = tags
	return t
}

// gatherCanonFiles reads every *.md in tasksDir (skipping sync-conflict copies),
// capturing each file's mtime and parsed tasks.
func gatherCanonFiles(tasksDir string) (map[string]fileState, error) {
	out := make(map[string]fileState)
	entries, err := os.ReadDir(tasksDir)
	if err != nil {
		if os.IsNotExist(err) {
			return out, nil
		}
		return nil, fmt.Errorf("read tasks dir: %w", err)
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if !strings.HasSuffix(name, ".md") || isSyncConflict(name) {
			continue
		}
		path := filepath.Join(tasksDir, name)
		fs, err := readFileState(path)
		if err != nil {
			return nil, err
		}
		out[path] = fs
	}
	return out, nil
}

// gatherProjectionFiles reads each configured project vault's projection file.
//
// Each projection's root must already exist (see requireProjectionRoot). An
// absent projection file reads as an empty projection, which is right for a
// new project but wrong when the vault itself is missing (typo, moved,
// unmounted): every previously synced id would then look "deleted in
// projection" and be removed from canon, and the write would create a fake
// vault tree (writeFileAtomic creates missing parent dirs, QI-15). So a
// missing root fails the run before Decide; subdirectories inside an existing
// vault (e.g. a fresh 10-tasks/) are still created on write.
//
// Only a missing root is caught here. A vault whose root exists but whose
// projection file has not arrived yet (a partial Obsidian Sync) is caught
// after the base is loaded, by requireSyncedProjectionFiles.
//
// A configured project whose files look like sync-conflict copies is refused
// (see requireSyncableNames) rather than skipped, so every configured
// projection is gathered and seen by the guards.
func gatherProjectionFiles(vaults []config.ProjectConfig) (map[string]fileState, error) {
	out := make(map[string]fileState)
	for _, pv := range vaults {
		if err := requireSyncableNames(pv); err != nil {
			return nil, err
		}
		if err := requireProjectionRoot(pv); err != nil {
			return nil, err
		}
		fs, err := readFileState(pv.File)
		if err != nil {
			return nil, err
		}
		out[pv.File] = fs
	}
	return out, nil
}

// requireSyncableNames errors when a configured project's projection file, or
// its canon file in the main vault (<flattened tag>.md), has a name the scans
// skip as an Obsidian Sync conflict copy (isSyncConflict). Skipping is right
// for real conflict copies, but a configured path that matches can only lose
// tasks: sync writes the file, the next pass ignores it, and the tasks look
// deleted on that side (Case 5 for a projection, Case 6 for canon). Found in
// the Copilot review of #100.
func requireSyncableNames(pv config.ProjectConfig) error {
	if isSyncConflict(filepath.Base(pv.File)) {
		return fmt.Errorf("project %q: task_file %s looks like a sync-conflict copy and would be ignored by sync "+
			"(set task_file to a name without \"sync-conflict\"/\"conflicted copy\" and move the file there)",
			pv.Project, pv.File)
	}
	if canonName := flattenProject(pv.Project) + ".md"; isSyncConflict(canonName) {
		return fmt.Errorf("project %q: its main-vault task file %s looks like a sync-conflict copy and would be ignored by sync (rename the project)",
			pv.Project, canonName)
	}
	return nil
}

// requireSyncedProjectionFiles errors when a gathered projection file is
// absent but tasks this machine synced to it are still in canon (QI-17). An
// absent file reads as an empty projection, so each such id would fall into
// engine Case 5 ("deleted in projection") and be deleted from canon. That is
// right only when the user really emptied the file; an absent file far more
// likely means the vault is being re-synced to this machine and the file has
// not arrived yet, or it was moved or renamed, or task_file changed. So
// refuse before Decide, writing nothing and committing no base. Every
// offending project is reported.
//
// Only the ids Case 5 would delete are counted: base row for this project,
// still in canon under it, and absent from every projection. A project with
// none — never synced, or its synced tasks since deleted or reassigned —
// proceeds and gets its file created. A present-but-empty file is an
// explicit "delete these" and is not refused.
//
// The sync base is machine-local (qi.db), so this cannot catch a machine
// that never synced the project (empty base): there the first pass writes a
// fresh projection from canon and seeds the base; what qi sees when the real
// file lands depends on Obsidian Sync's merge (its conflict copies are
// ignored by gather).
func requireSyncedProjectionFiles(vaults []config.ProjectConfig, projFiles map[string]fileState,
	canon, proj map[string]domain.Task, base map[string]index.SyncBase) error {
	atRisk := make(map[string]int)
	for id, b := range base {
		c, inCanon := canon[id]
		if _, inProj := proj[id]; !inCanon || inProj || c.Project != b.Project {
			continue
		}
		atRisk[b.Project]++
	}
	var errs []error
	for _, pv := range vaults {
		fs, ok := projFiles[pv.File]
		if !ok || fs.exists {
			continue
		}
		if n := atRisk[pv.Project]; n > 0 {
			errs = append(errs, fmt.Errorf("project %q: projection file %s missing but %d synced task(s) still in canon "+
				"(wait for the vault to sync, or restore/move the file; create it empty only to delete them from canon)",
				pv.Project, pv.File, n))
		}
	}
	return errors.Join(errs...)
}

// requireProjectionRoot errors unless the directory that anchors pv's
// projection file exists and is a directory. For a file inside the vault the
// anchor is the vault root, so missing subdirectories may still be created on
// write. For a file outside it (an absolute task_file/path escape) or with no
// VaultPath, the anchor is the file's own directory: nothing is created
// outside a known vault.
func requireProjectionRoot(pv config.ProjectConfig) error {
	what, root := "projection dir", filepath.Dir(pv.File)
	hint := "create it, or put task_file inside the vault"
	if pv.VaultPath != "" {
		if rel, err := filepath.Rel(pv.VaultPath, pv.File); err == nil &&
			rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			what, root = "vault", pv.VaultPath
			hint = "check vault_path; sync never creates a vault root"
		}
	}
	info, err := os.Stat(root)
	if err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("project %q: %s %s not found (%s)", pv.Project, what, root, hint)
		}
		return fmt.Errorf("project %q: stat %s %s: %w", pv.Project, what, root, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("project %q: %s %s is not a directory", pv.Project, what, root)
	}
	return nil
}

// readFileState captures the mtime then the parsed tasks of a file. One stat
// decides existence (ReadFileMtime is zero only for an absent file); an
// absent file yields exists=false and is never created. mtime is read first
// so it reflects the on-disk state no later than the content read; a write
// that lands between the two only makes the TOCTOU guard stricter (false
// abort, then retry), never looser. A file deleted after the stat is still
// read through its open descriptor, or fails here with an error — it is
// never read as empty (QI-17).
func readFileState(path string) (fileState, error) {
	mtime, err := vault.ReadFileMtime(path)
	if err != nil {
		return fileState{}, err
	}
	if mtime.IsZero() {
		return fileState{path: path}, nil
	}
	tasks, err := vault.ReadExistingTasks(path)
	if err != nil {
		return fileState{}, fmt.Errorf("read %s: %w", path, err)
	}
	return fileState{path: path, exists: true, mtime: mtime, tasks: tasks}, nil
}

// renderTargets maps the plan's per-project task sets onto absolute file paths.
// Canon files: <tasksDir>/<flatten(project)>.md. Projection files: the
// configured project file for that project.
func renderTargets(
	cfg config.Config,
	tasksDir string,
	canonFiles map[string]fileState,
	projFiles map[string]fileState,
	plan Plan,
) (canonByPath, projByPath map[string][]domain.Task) {
	canonByPath = make(map[string][]domain.Task)
	projByPath = make(map[string][]domain.Task)

	for project, tasks := range plan.CanonByProject {
		path := filepath.Join(tasksDir, flattenProject(project)+".md")
		canonByPath[path] = append(canonByPath[path], tasks...)
	}

	projFileFor := make(map[string]string, len(cfg.Projects))
	for _, pv := range cfg.Projects {
		projFileFor[pv.Project] = pv.File
	}
	for project, tasks := range plan.ProjByProject {
		path, ok := projFileFor[project]
		if !ok {
			continue
		}
		projByPath[path] = append(projByPath[path], tasks...)
	}
	return canonByPath, projByPath
}

// isSyncConflict reports whether a filename is an Obsidian Sync conflict copy,
// which must be skipped during all scans (mirrors service.isSyncConflict).
func isSyncConflict(name string) bool {
	lower := strings.ToLower(name)
	return strings.Contains(lower, "sync-conflict") || strings.Contains(lower, "conflicted copy")
}

// flattenProject mirrors the main-vault filename rule: "/" -> "-".
func flattenProject(project string) string {
	if project == "" {
		return "inbox"
	}
	return strings.ReplaceAll(project, "/", "-")
}

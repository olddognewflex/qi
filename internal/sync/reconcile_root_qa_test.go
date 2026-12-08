// QA Author — adversarial tests
// Break-It dimensions covered: partial failure (failed run must not touch
// canon/base/other projections), idempotency & retries (recovery after a
// failed run), null/missing (missing vault, missing subdirs, dangling
// symlink, relative VaultPath), encoding & input (".."-prefixed dir names),
// boundary (rel == ".."), dry-run parity.
//
// QI-15: writeFileAtomic now creates missing parent dirs; requireProjectionRoot
// is what stops that from fabricating a vault tree for a missing/typo'd vault
// and from reading a vanished vault as an empty projection (engine Case 5 would
// then delete the task from canon).

package sync

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"qi/internal/config"
	"qi/internal/index"
)

func loadBase(t *testing.T, idx *index.Indexer) map[string]index.SyncBase {
	t.Helper()
	b, err := idx.LoadSyncState()
	if err != nil {
		t.Fatalf("load sync state: %v", err)
	}
	return b
}

func assertAbsent(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Errorf("%s must not exist (lstat err = %v)", path, err)
	}
}

// Gap 1: a failed (vanished-vault) run must leave canon bytes and the sync
// base exactly as they were, and once the vault comes back a normal reconcile
// must find the task still in canon, projection and base.
func TestReconcile_VanishedVault_BasePreservedAndRecovers(t *testing.T) {
	h := newHarness(t)
	writeFile(t, h.canonFoo, "- [ ] alpha #foo ^qi-00000001\n")
	h.reconcile()

	vaultDir := h.cfg.Projects[0].VaultPath
	projBefore := readFile(t, h.projFile)
	canonBefore := readFile(t, h.canonFoo)
	baseBefore := loadBase(t, h.idx)
	if _, ok := baseBefore["qi-00000001"]; !ok {
		t.Fatalf("precondition: first reconcile did not record base for qi-00000001: %+v", baseBefore)
	}

	if err := os.RemoveAll(vaultDir); err != nil {
		t.Fatal(err)
	}
	if _, err := Reconcile(h.cfg, h.idx, false); err == nil {
		t.Fatal("want error for vanished vault, got nil")
	}

	if got := readFile(t, h.canonFoo); got != canonBefore {
		t.Errorf("canon changed by failed run:\nbefore %q\nafter  %q", canonBefore, got)
	}
	if got := loadBase(t, h.idx); !reflect.DeepEqual(got, baseBefore) {
		t.Errorf("sync base changed by failed run:\nbefore %+v\nafter  %+v", baseBefore, got)
	}
	assertAbsent(t, vaultDir)

	// Vault comes back (remounted / re-synced) with its projection intact.
	writeFile(t, h.projFile, projBefore)
	h.reconcile()

	for _, f := range []string{h.canonFoo, h.projFile} {
		if got := readFile(t, f); !strings.Contains(got, "qi-00000001") || !strings.Contains(got, "alpha") {
			t.Errorf("%s lost the task after recovery: %q", f, got)
		}
	}
	if _, ok := loadBase(t, h.idx)["qi-00000001"]; !ok {
		t.Error("base lost qi-00000001 after recovery")
	}
}

// Gap 2: dry-run shares the gather guard. A missing vault root must fail the
// dry run too (not report a plan that would delete canon), and create nothing.
func TestReconcile_DryRun_MissingVaultRoot_ErrorsAndCreatesNothing(t *testing.T) {
	h := newHarness(t)
	missing := filepath.Join(t.TempDir(), "no-such-vault")
	h.cfg.Projects[0].VaultPath = missing
	h.cfg.Projects[0].File = filepath.Join(missing, "10-tasks", "foo.md")
	writeFile(t, h.canonFoo, "- [ ] alpha #foo ^qi-00000001\n")

	rep, err := Reconcile(h.cfg, h.idx, true)
	if err == nil || !strings.Contains(err.Error(), "no-such-vault") {
		t.Fatalf("dry run: want error naming the missing vault, got err=%v rep=%+v", err, rep)
	}
	assertAbsent(t, missing)
	if len(loadBase(t, h.idx)) != 0 {
		t.Error("dry run committed base")
	}
}

// Dry-run on a fresh (existing) vault without 10-tasks/ reports the planned
// projection file but must not create the dir: only a real write creates it.
func TestReconcile_DryRun_FreshVault_PlansButCreatesNoDir(t *testing.T) {
	h := newHarness(t)
	tasksDir := filepath.Dir(h.projFile)
	if err := os.RemoveAll(tasksDir); err != nil {
		t.Fatal(err)
	}
	writeFile(t, h.canonFoo, "- [ ] alpha #foo ^qi-00000001\n")

	rep, err := Reconcile(h.cfg, h.idx, true)
	if err != nil {
		t.Fatalf("dry run on fresh vault: %v", err)
	}
	if fc, ok := rep.Files[h.projFile]; !ok || fc.Added != 1 {
		t.Errorf("dry run should plan +1 for %s, got %+v", h.projFile, rep.Files)
	}
	assertAbsent(t, tasksDir)
}

// One missing vault among several fails the whole run before any write: the
// healthy project's projection does not get a partial update and the missing
// project's canon is not Case-5-deleted.
func TestReconcile_OneVaultMissing_NoPartialWrites(t *testing.T) {
	h := newHarness(t, "foo", "bar")
	canonBar := h.canonFileFor("bar")
	projFoo := h.projFileFor("foo")
	writeFile(t, h.canonFoo, "- [ ] alpha #foo ^qi-00000001\n")
	writeFile(t, canonBar, "- [ ] beta #bar ^qi-00000002\n")
	h.reconcile()

	projFooBefore := readFile(t, projFoo)
	canonBarBefore := readFile(t, canonBar)
	baseBefore := loadBase(t, h.idx)

	// bar's vault vanishes; meanwhile a new foo task lands on main.
	if err := os.RemoveAll(h.cfg.Projects[1].VaultPath); err != nil {
		t.Fatal(err)
	}
	writeFile(t, h.canonFoo, "- [ ] alpha #foo ^qi-00000001\n- [ ] gamma #foo ^qi-00000003\n")

	if _, err := Reconcile(h.cfg, h.idx, false); err == nil || !strings.Contains(err.Error(), `"bar"`) {
		t.Fatalf("want error naming project bar, got %v", err)
	}
	if got := readFile(t, projFoo); got != projFooBefore {
		t.Errorf("healthy projection written during failed run:\nbefore %q\nafter  %q", projFooBefore, got)
	}
	if got := readFile(t, canonBar); got != canonBarBefore {
		t.Errorf("canon for missing-vault project changed:\nbefore %q\nafter  %q", canonBarBefore, got)
	}
	if got := loadBase(t, h.idx); !reflect.DeepEqual(got, baseBefore) {
		t.Errorf("base changed by failed run:\nbefore %+v\nafter  %+v", baseBefore, got)
	}
	assertAbsent(t, h.cfg.Projects[1].VaultPath)
}

// Gap 3: a client-level task_file projection (synthetic project), built by the
// real config loader so the unexported synthetic flag is genuinely set.
func loadClientProjection(t *testing.T, h *harness, clientVault string) config.ProjectConfig {
	t.Helper()
	t.Setenv("QI_VAULT_PATH", "")
	t.Setenv("QI_TASK_FILE_PATH", "")
	cfgPath := filepath.Join(t.TempDir(), "config.toml")
	writeFile(t, cfgPath, `vault_path = "`+h.cfg.VaultPath+`"
task_file_path = "`+h.cfg.TaskFilePath+`"

[[client]]
name = "acme"
vault_path = "`+clientVault+`"
task_file = "10-tasks/acme.md"
`)
	loaded, err := config.LoadFrom(cfgPath)
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	if len(loaded.Projects) != 1 || !loaded.Projects[0].IsSynthetic() {
		t.Fatalf("want exactly one synthetic client projection, got %+v", loaded.Projects)
	}
	pv := loaded.Projects[0]
	if want := filepath.Join(clientVault, "10-tasks", "acme.md"); pv.File != want || pv.VaultPath != clientVault {
		t.Fatalf("synthetic projection = %+v, want File %s VaultPath %s", pv, want, clientVault)
	}
	return pv
}

func TestReconcile_SyntheticClientProjection_MissingVault_Errors(t *testing.T) {
	h := newHarness(t)
	clientVault := filepath.Join(t.TempDir(), "acme-vault")
	h.cfg.Projects = []config.ProjectConfig{loadClientProjection(t, h, clientVault)}
	canonAcme := h.canonFileFor("acme")
	writeFile(t, canonAcme, "- [ ] invoice #acme ^qi-00000001\n")

	_, err := Reconcile(h.cfg, h.idx, false)
	if err == nil || !strings.Contains(err.Error(), "acme-vault") {
		t.Fatalf("want error naming the missing client vault, got %v", err)
	}
	assertAbsent(t, clientVault)
	if got := readFile(t, canonAcme); !strings.Contains(got, "qi-00000001") {
		t.Errorf("canon lost client task: %q", got)
	}
}

func TestReconcile_SyntheticClientProjection_FreshVault_CreatesFile(t *testing.T) {
	h := newHarness(t)
	clientVault := filepath.Join(t.TempDir(), "acme-vault")
	if err := os.MkdirAll(clientVault, 0o755); err != nil {
		t.Fatal(err)
	}
	pv := loadClientProjection(t, h, clientVault)
	h.cfg.Projects = []config.ProjectConfig{pv}
	writeFile(t, h.canonFileFor("acme"), "- [ ] invoice #acme ^qi-00000001\n")

	h.reconcile()

	if got := readFile(t, pv.File); !strings.Contains(got, "qi-00000001") || !strings.Contains(got, "invoice") {
		t.Errorf("client projection not created with task: %q", got)
	}
}

// Gap 5a: a project `path` subdir nests the projection several dirs deep
// inside an existing vault; all intermediate dirs are created on write.
func TestReconcile_NestedPathSubdirsMissing_Created(t *testing.T) {
	h := newHarness(t)
	vaultDir := h.cfg.Projects[0].VaultPath
	if err := os.RemoveAll(filepath.Join(vaultDir, "10-tasks")); err != nil {
		t.Fatal(err)
	}
	h.cfg.Projects[0].File = filepath.Join(vaultDir, "clients", "acme", "billing", "10-tasks", "foo.md")
	writeFile(t, h.canonFoo, "- [ ] alpha #foo ^qi-00000001\n")

	h.reconcile()

	if got := readFile(t, h.cfg.Projects[0].File); !strings.Contains(got, "qi-00000001") {
		t.Errorf("nested projection not created: %q", got)
	}
}

// Gap 5b: VaultPath that exists as a regular file is rejected, and the file
// is not clobbered or turned into a dir.
func TestReconcile_VaultPathIsRegularFile_Errors(t *testing.T) {
	h := newHarness(t)
	notDir := filepath.Join(t.TempDir(), "vault.md")
	writeFile(t, notDir, "i am a file\n")
	h.cfg.Projects[0].VaultPath = notDir
	h.cfg.Projects[0].File = filepath.Join(notDir, "10-tasks", "foo.md")
	writeFile(t, h.canonFoo, "- [ ] alpha #foo ^qi-00000001\n")

	_, err := Reconcile(h.cfg, h.idx, false)
	if want := "vault " + notDir + " is not a directory"; err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("want error containing %q, got %v", want, err)
	}
	if got := readFile(t, notDir); got != "i am a file\n" {
		t.Errorf("regular-file vault path clobbered: %q", got)
	}
}

// Gap 5c: a previously synced vault whose path is now a dangling symlink
// (external volume unmounted, cloud folder gone). Stat (not Lstat) must be
// used so it counts as missing: reading through the link yields an empty
// projection, which without the guard Case-5-deletes the task from canon.
// Nothing may be created through the link.
func TestReconcile_SyncedVaultBecomesDanglingSymlink_Errors(t *testing.T) {
	h := newHarness(t)
	tmp := t.TempDir()
	realVault := filepath.Join(tmp, "volume", "vault")
	link := filepath.Join(tmp, "vault-link")
	if err := os.MkdirAll(realVault, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realVault, link); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	h.cfg.Projects[0].VaultPath = link
	h.cfg.Projects[0].File = filepath.Join(link, "10-tasks", "foo.md")
	writeFile(t, h.canonFoo, "- [ ] alpha #foo ^qi-00000001\n")
	h.reconcile()

	canonBefore := readFile(t, h.canonFoo)
	baseBefore := loadBase(t, h.idx)

	// Unmount: the link stays, its target disappears.
	volume := filepath.Join(tmp, "volume")
	if err := os.RemoveAll(volume); err != nil {
		t.Fatal(err)
	}

	if _, err := Reconcile(h.cfg, h.idx, false); err == nil || !strings.Contains(err.Error(), "vault-link") {
		t.Fatalf("want error naming the dangling vault link, got %v", err)
	}
	if got := readFile(t, h.canonFoo); got != canonBefore {
		t.Errorf("canon changed while vault unmounted:\nbefore %q\nafter  %q", canonBefore, got)
	}
	if got := loadBase(t, h.idx); !reflect.DeepEqual(got, baseBefore) {
		t.Errorf("base changed while vault unmounted:\nbefore %+v\nafter  %+v", baseBefore, got)
	}
	assertAbsent(t, volume)
}

// requireProjectionRoot's inside/outside-vault predicate. The checked dir is
// always missing so the error text tells which anchor was chosen:
// "vault <path> not found" = inside, "projection dir <path> not found" = outside.
func TestRequireProjectionRoot_InsideOutsidePredicate(t *testing.T) {
	tmp := t.TempDir()
	grand := filepath.Join(tmp, "missing-grandparent")
	parent := filepath.Join(grand, "parent")
	vaultDir := filepath.Join(parent, "vault")

	tests := []struct {
		name      string
		vaultPath string
		file      string
		wantWhat  string // "vault" or "projection dir"
		wantRoot  string
	}{
		{
			name:      "file in vault subdir: inside, vault root checked",
			vaultPath: vaultDir,
			file:      filepath.Join(vaultDir, "10-tasks", "x.md"),
			wantWhat:  "vault", wantRoot: vaultDir,
		},
		{
			name:      "in-vault dir named ..foo: inside",
			vaultPath: vaultDir,
			file:      filepath.Join(vaultDir, "..foo", "x.md"),
			wantWhat:  "vault", wantRoot: vaultDir,
		},
		{
			name:      "file equal to vault's parent (rel ..): outside",
			vaultPath: vaultDir,
			file:      parent,
			wantWhat:  "projection dir", wantRoot: grand,
		},
		{
			name:      "sibling ..foo outside the vault: outside",
			vaultPath: vaultDir,
			file:      filepath.Join(parent, "..foo", "x.md"),
			wantWhat:  "projection dir", wantRoot: filepath.Join(parent, "..foo"),
		},
		{
			name:      "sibling sharing the vault's name prefix (vault2): outside",
			vaultPath: vaultDir,
			file:      filepath.Join(parent, "vault2", "x.md"),
			wantWhat:  "projection dir", wantRoot: filepath.Join(parent, "vault2"),
		},
		{
			name:      "relative VaultPath with absolute File: falls back to Dir(File)",
			vaultPath: filepath.Join("rel", "vault"),
			file:      filepath.Join(parent, "x.md"),
			wantWhat:  "projection dir", wantRoot: parent,
		},
		{
			name:      "no VaultPath: Dir(File)",
			vaultPath: "",
			file:      filepath.Join(parent, "10-tasks", "x.md"),
			wantWhat:  "projection dir", wantRoot: filepath.Join(parent, "10-tasks"),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := requireProjectionRoot(config.ProjectConfig{Project: "p", VaultPath: tt.vaultPath, File: tt.file})
			if err == nil {
				t.Fatalf("want not-found error, got nil")
			}
			want := tt.wantWhat + " " + tt.wantRoot + " not found"
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error = %q, want substring %q", err.Error(), want)
			}
			if !strings.Contains(err.Error(), `project "p"`) {
				t.Errorf("error = %q, want it to name the project", err.Error())
			}
		})
	}
}

// Existing anchors pass; a regular-file anchor is "not a directory".
func TestRequireProjectionRoot_ExistingAndNonDir(t *testing.T) {
	vaultDir := t.TempDir()
	if err := requireProjectionRoot(config.ProjectConfig{Project: "p", VaultPath: vaultDir,
		File: filepath.Join(vaultDir, "a", "b", "10-tasks", "x.md")}); err != nil {
		t.Errorf("existing vault, missing subdirs: want nil, got %v", err)
	}

	f := filepath.Join(t.TempDir(), "file")
	writeFile(t, f, "x")
	err := requireProjectionRoot(config.ProjectConfig{Project: "p", File: filepath.Join(f, "x.md")})
	if err == nil || !strings.Contains(err.Error(), "projection dir "+f+" is not a directory") {
		t.Errorf("out-of-vault regular-file dir: want 'projection dir %s is not a directory', got %v", f, err)
	}
}

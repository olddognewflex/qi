package sync

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// QI-17: a projection file that is absent while the sync base still holds rows
// for its project (vault root present, file not yet synced to this machine, or
// removed) must not read as "every synced task was deleted in the projection"
// — engine Case 5 would delete them all from canon.

func TestReconcile_SyncedProjectionFileMissing_Errors(t *testing.T) {
	h := newHarness(t)
	writeFile(t, h.canonFoo, "- [ ] alpha #foo ^qi-00000001\n- [ ] beta #foo ^qi-00000002\n")
	h.reconcile()

	canonBefore := readFile(t, h.canonFoo)
	baseBefore, err := h.idx.LoadSyncState()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(h.projFile); err != nil {
		t.Fatal(err)
	}

	_, err = Reconcile(h.cfg, h.idx, false)
	if err == nil {
		t.Fatal("want error for missing synced projection file, got nil")
	}
	for _, want := range []string{`"foo"`, h.projFile, "2 synced task"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %q", err, want)
		}
	}
	if got := readFile(t, h.canonFoo); got != canonBefore {
		t.Errorf("canon changed:\nbefore %q\nafter  %q", canonBefore, got)
	}
	baseAfter, err := h.idx.LoadSyncState()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(baseAfter, baseBefore) {
		t.Errorf("sync base changed:\nbefore %+v\nafter  %+v", baseBefore, baseAfter)
	}
	if _, statErr := os.Stat(h.projFile); !os.IsNotExist(statErr) {
		t.Errorf("projection file was recreated (stat err = %v)", statErr)
	}

	// Once the file arrives (sync finished / restored), reconcile proceeds and
	// nothing was lost.
	writeFile(t, h.projFile, "- [ ] alpha #foo ^qi-00000001\n- [ ] beta #foo ^qi-00000002\n")
	h.reconcile()
	for _, id := range []string{"qi-00000001", "qi-00000002"} {
		if !strings.Contains(readFile(t, h.canonFoo), id) {
			t.Errorf("canon lost %s after the file came back", id)
		}
	}
}

func TestReconcile_SyncedProjectionFileMissing_DryRunErrors(t *testing.T) {
	h := newHarness(t)
	writeFile(t, h.canonFoo, "- [ ] alpha #foo ^qi-00000001\n")
	h.reconcile()
	if err := os.Remove(h.projFile); err != nil {
		t.Fatal(err)
	}
	if _, err := Reconcile(h.cfg, h.idx, true); err == nil {
		t.Fatal("dry run: want error for missing synced projection file, got nil")
	}
}

// The remedy the error offers: an EMPTY (present) projection file is an
// explicit "delete these", and still deletes them from canon.
func TestReconcile_EmptiedProjectionFile_StillDeletes(t *testing.T) {
	h := newHarness(t)
	writeFile(t, h.canonFoo, "- [ ] alpha #foo ^qi-00000001\n")
	h.reconcile()
	writeFile(t, h.projFile, "")

	h.reconcile()
	if got := readFile(t, h.canonFoo); strings.Contains(got, "qi-00000001") {
		t.Errorf("emptied projection should delete from canon, canon = %q", got)
	}
}

// A project that has never synced (no base rows) still gets its projection
// file created on first sync — the QI-15 path is unaffected.
func TestReconcile_NewProjectionFileMissing_Created(t *testing.T) {
	h := newHarness(t) // the harness never creates the projection file
	writeFile(t, h.canonFoo, "- [ ] alpha #foo ^qi-00000001\n")

	h.reconcile()
	if got := readFile(t, h.projFile); !strings.Contains(got, "qi-00000001") {
		t.Errorf("new projection not written: %q", got)
	}
}

// Only the project whose file is missing matters: base rows for OTHER
// projects must not trip the guard for a brand-new project's absent file.
func TestReconcile_OtherProjectBase_DoesNotBlockNewProjection(t *testing.T) {
	h := newHarness(t, "foo", "bar")
	writeFile(t, h.canonFoo, "- [ ] alpha #foo ^qi-00000001\n")
	h.reconcile() // base now has a foo row; bar has never had a task

	barFile := h.projFileFor("bar")
	if err := os.Remove(barFile); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	writeFile(t, h.canonFileFor("bar"), "- [ ] gamma #bar ^qi-00000003\n")

	h.reconcile()
	if got := readFile(t, barFile); !strings.Contains(got, "qi-00000003") {
		t.Errorf("bar projection not written: %q", got)
	}
}

// A synced task reassigned in canon from foo to a never-synced bar keeps a
// base row under foo until this pass commits. bar's absent file must not be
// refused (bar has nothing at risk), and the task lands in bar's projection.
func TestReconcile_ReassignedToNewProject_NotBlocked(t *testing.T) {
	h := newHarness(t, "foo", "bar")
	writeFile(t, h.canonFoo, "- [ ] alpha #foo ^qi-00000001\n")
	h.reconcile()

	writeFile(t, h.canonFoo, "")
	writeFile(t, h.canonFileFor("bar"), "- [ ] alpha #bar ^qi-00000001\n")

	h.reconcile()
	if got := readFile(t, h.projFileFor("bar")); !strings.Contains(got, "qi-00000001") {
		t.Errorf("reassigned task not in bar projection: %q", got)
	}
	if got := readFile(t, h.projFile); strings.Contains(got, "qi-00000001") {
		t.Errorf("reassigned task still in foo projection: %q", got)
	}
}

// Nothing at risk: a synced project whose tasks were all deleted from canon
// (base rows linger) proceeds even though its file is gone.
func TestReconcile_MissingFileNothingAtRisk_Proceeds(t *testing.T) {
	h := newHarness(t)
	writeFile(t, h.canonFoo, "- [ ] alpha #foo ^qi-00000001\n")
	h.reconcile()

	writeFile(t, h.canonFoo, "")
	if err := os.Remove(h.projFile); err != nil {
		t.Fatal(err)
	}
	if _, err := Reconcile(h.cfg, h.idx, false); err != nil {
		t.Fatalf("nothing at risk should proceed, got %v", err)
	}
	base, err := h.idx.LoadSyncState()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := base["qi-00000001"]; ok {
		t.Errorf("stale base row not dropped: %+v", base)
	}
}

// Every offending project is reported, not just the first.
func TestReconcile_SeveralMissingFiles_AllReported(t *testing.T) {
	h := newHarness(t, "foo", "bar")
	writeFile(t, h.canonFoo, "- [ ] alpha #foo ^qi-00000001\n")
	writeFile(t, h.canonFileFor("bar"), "- [ ] beta #bar ^qi-00000002\n")
	h.reconcile()

	for _, p := range []string{"foo", "bar"} {
		if err := os.Remove(h.projFileFor(p)); err != nil {
			t.Fatal(err)
		}
	}
	_, err := Reconcile(h.cfg, h.idx, false)
	if err == nil {
		t.Fatal("want error, got nil")
	}
	for _, want := range []string{`"foo"`, `"bar"`} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not report project %s", err, want)
		}
	}
}

// Pins the reassignment exclusion: foo's file is gone, but its only synced
// task was moved to bar in canon, so nothing in foo is at risk (the engine
// takes the reassignment branch, not Case 5). Reconcile proceeds, the task
// lands in bar, and foo's file is not recreated.
func TestReconcile_MissingFileTaskReassignedAway_Proceeds(t *testing.T) {
	h := newHarness(t, "foo", "bar")
	writeFile(t, h.canonFoo, "- [ ] alpha #foo ^qi-00000001\n")
	h.reconcile()

	if err := os.Remove(h.projFile); err != nil {
		t.Fatal(err)
	}
	writeFile(t, h.canonFoo, "")
	writeFile(t, h.canonFileFor("bar"), "- [ ] alpha #bar ^qi-00000001\n")

	if _, err := Reconcile(h.cfg, h.idx, false); err != nil {
		t.Fatalf("reassigned-away task should not block, got %v", err)
	}
	if got := readFile(t, h.projFileFor("bar")); !strings.Contains(got, "qi-00000001") {
		t.Errorf("reassigned task not in bar projection: %q", got)
	}
	if _, err := os.Stat(h.projFile); !os.IsNotExist(err) {
		t.Errorf("foo projection was recreated (stat err = %v)", err)
	}
}

// Copilot review on #100: a configured projection path that looks like an
// Obsidian Sync conflict copy is skipped by gather, so the missing-file guard
// never sees it and Case 5 deletes the synced tasks from canon. Such a path
// can only lose tasks (sync writes it, then ignores it), so it is refused.
func TestReconcile_ConfiguredProjectionLooksLikeConflictCopy_Errors(t *testing.T) {
	h := newHarness(t)
	writeFile(t, h.canonFoo, "- [ ] alpha #foo ^qi-00000001\n")
	h.reconcile()

	renamed := strings.TrimSuffix(h.projFile, ".md") + ".sync-conflict-20261209.md"
	if err := os.Rename(h.projFile, renamed); err != nil {
		t.Fatal(err)
	}
	h.cfg.Projects[0].File = renamed

	_, err := Reconcile(h.cfg, h.idx, false)
	if err == nil || !strings.Contains(err.Error(), renamed) {
		t.Fatalf("want error naming the conflict-copy-looking task_file, got %v", err)
	}
	if got := readFile(t, h.canonFoo); !strings.Contains(got, "qi-00000001") {
		t.Errorf("canon lost task: %q", got)
	}
}

// Same trap on the canon side: a project tag whose canon file name
// (<tag>.md) looks like a conflict copy is skipped by the canon scan.
func TestReconcile_ProjectTagLooksLikeConflictCopy_Errors(t *testing.T) {
	h := newHarness(t, "fix-sync-conflict")
	// A neutral task_file, so only the canon-name check can fire.
	h.cfg.Projects[0].File = filepath.Join(filepath.Dir(h.projFile), "tasks.md")
	_, err := Reconcile(h.cfg, h.idx, false)
	if err == nil || !strings.Contains(err.Error(), "fix-sync-conflict.md") || !strings.Contains(err.Error(), "rename the project") {
		t.Fatalf("want canon-name error naming fix-sync-conflict.md, got %v", err)
	}
}

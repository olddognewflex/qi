// QA Author — adversarial tests
// Break-It dimensions covered: error propagation (MkdirAll failure is
// attributed and wrapped), partial failure (nothing clobbered or left behind
// on error), guard ordering (a refused guarded write creates no dirs),
// null/missing (callers other than sync that now inherit dir creation).

package vault

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Gap 4: a parent path component is a regular file. WriteGuarded must fail
// (its pre-write stat already sees ENOTDIR, which is not "absent"), leave the
// blocking file byte for byte, and leave no temp file behind next to it.
func TestWriteGuarded_ParentComponentIsRegularFile_Errors(t *testing.T) {
	root := t.TempDir()
	blocker := filepath.Join(root, "10-tasks")
	if err := os.WriteFile(blocker, []byte("i am a file\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(blocker, "sub", "acme.md")

	err := WriteGuarded(path, []byte("- [ ] task\n"), time.Time{})
	if err == nil {
		t.Fatal("want error when a parent component is a regular file, got nil")
	}
	if !errors.Is(err, syscall.ENOTDIR) {
		t.Errorf("error should wrap ENOTDIR, got %v", err)
	}
	assertOnlyBlocker(t, root, blocker)
}

// writeFileAtomic itself (the layer the QI-15 MkdirAll lives in) must report
// a regular-file parent as a dir-creation failure, not fall through to a
// misleading CreateTemp error, and must not clobber the blocker.
func TestWriteFileAtomic_ParentComponentIsRegularFile_CreateDirError(t *testing.T) {
	root := t.TempDir()
	blocker := filepath.Join(root, "10-tasks")
	if err := os.WriteFile(blocker, []byte("i am a file\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	err := writeFileAtomic(filepath.Join(blocker, "sub", "acme.md"), []byte("x"), 0o644)
	if err == nil || !errors.Is(err, syscall.ENOTDIR) {
		t.Fatalf("want ENOTDIR-wrapping error, got %v", err)
	}
	if !strings.HasPrefix(err.Error(), "create dir:") {
		t.Errorf("error should be attributed to dir creation, got %q", err.Error())
	}
	assertOnlyBlocker(t, root, blocker)
}

// The guard sees an absent file (ENOENT) but the missing parent cannot be
// created (read-only ancestor): WriteGuarded must surface the create-dir error.
func TestWriteGuarded_ParentNotCreatable_ReturnsCreateDirError(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	ro := filepath.Join(t.TempDir(), "ro-vault")
	if err := os.Mkdir(ro, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(ro, 0o755) })

	err := WriteGuarded(filepath.Join(ro, "10-tasks", "acme.md"), []byte("x"), time.Time{})
	if err == nil || !errors.Is(err, os.ErrPermission) {
		t.Fatalf("want permission error, got %v", err)
	}
	if !strings.Contains(err.Error(), "create dir") {
		t.Errorf("error should be attributed to dir creation, got %q", err.Error())
	}
	if entries, _ := os.ReadDir(ro); len(entries) != 0 {
		t.Errorf("read-only vault gained entries: %v", entries)
	}
}

func assertOnlyBlocker(t *testing.T, root, blocker string) {
	t.Helper()
	if b, rerr := os.ReadFile(blocker); rerr != nil || string(b) != "i am a file\n" {
		t.Errorf("blocking file changed: %q (err %v)", b, rerr)
	}
	entries, _ := os.ReadDir(root)
	if len(entries) != 1 {
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Errorf("stray entries left in %s: %v", root, names)
	}
}

// The mtime guard must be checked before any dir is created: a refused write
// (caller expected an existing file that is gone) must not fabricate the tree.
func TestWriteGuarded_RefusedWrite_CreatesNoDirs(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "gone-vault")
	path := filepath.Join(missing, "10-tasks", "acme.md")

	err := WriteGuarded(path, []byte("- [ ] task\n"), time.Now())
	if !errors.Is(err, ErrConcurrentModification) {
		t.Fatalf("want ErrConcurrentModification, got %v", err)
	}
	if _, serr := os.Lstat(missing); !os.IsNotExist(serr) {
		t.Errorf("refused write created %s (lstat err = %v)", missing, serr)
	}
}

// Other writeFileAtomic callers inherit dir creation: AppendToSection on a
// daily note whose dated dir does not exist yet now succeeds (the session-log
// skill's comment relies on this).
func TestAppendToSection_MissingDailyDir_Created(t *testing.T) {
	path := filepath.Join(t.TempDir(), "30-daily", "2026", "12", "2026-12-08.md")

	if err := AppendToSection(path, "Logs", "- 09:00 hello"); err != nil {
		t.Fatalf("append into missing daily dir: %v", err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read daily: %v", err)
	}
	if !strings.Contains(string(b), "- 09:00 hello") {
		t.Errorf("daily note missing appended line: %q", b)
	}
}

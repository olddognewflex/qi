package commands

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"qi/internal/remotequeue"
	"qi/internal/service"
)

// QI-16: a drained capture keeps the time it was captured remotely
// (created_at, unix seconds from the Worker), not the drain time, so inbox
// date proposals anchor to when the user wrote it.

// drainAt runs one drain pass over rows with the drain clock fixed at now and
// returns the inbox file names it wrote.
func drainAt(t *testing.T, now time.Time, rows ...remotequeue.Task) ([]string, drainDirs) {
	t.Helper()
	w := &fakeWorker{pullBatches: [][]remotequeue.Task{rows}}
	drain, dirs := newDrain(t, w)
	drain.Now = func() time.Time { return now }

	summary, err := drain.Drain(context.Background(), 100)
	if err != nil {
		t.Fatalf("drain: %v", err)
	}
	if summary.Drained != len(rows) {
		t.Fatalf("summary = %+v, want %d drained", summary, len(rows))
	}
	entries, err := os.ReadDir(dirs.inboxDir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names, dirs
}

func TestDrain_CaptureKeepsCreatedAt(t *testing.T) {
	captured := time.Date(2026, 12, 7, 9, 0, 7, 0, time.Local) // Monday
	drainTime := time.Date(2026, 12, 9, 14, 30, 0, 0, time.Local)

	names, dirs := drainAt(t, drainTime, remotequeue.Task{
		ID: "qi-cccccccc", Text: "pay bill tomorrow", Kind: "capture", CreatedAt: captured.Unix(),
	})
	if len(names) != 1 || names[0] != "2026-12-07-090007.md" {
		t.Fatalf("inbox files = %v, want [2026-12-07-090007.md]", names)
	}
	b, err := os.ReadFile(filepath.Join(dirs.inboxDir, names[0]))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(b), "2026-12-07 09:00:07\n") {
		t.Errorf("header = %q, want capture time", b)
	}

	// The inbox reads the capture back anchored to Monday, not Wednesday.
	items, err := service.InboxService{InboxDir: dirs.inboxDir}.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || !items[0].Captured.Equal(captured) {
		t.Fatalf("inbox Captured = %+v, want %v", items, captured)
	}
}

func TestDrain_CaptureWithoutUsableCreatedAt_UsesDrainTime(t *testing.T) {
	drainTime := time.Date(2026, 12, 9, 14, 30, 0, 0, time.Local)
	cases := []struct {
		name      string
		createdAt int64
	}{
		{"missing", 0},
		{"negative", -5},
		{"future beyond skew", drainTime.Add(time.Hour).Unix()},
		{"milliseconds by mistake", drainTime.UnixMilli()},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			names, _ := drainAt(t, drainTime, remotequeue.Task{
				ID: "qi-cccccccc", Text: "idea", Kind: "capture", CreatedAt: tc.createdAt,
			})
			if len(names) != 1 || names[0] != "2026-12-09-143000.md" {
				t.Fatalf("inbox files = %v, want drain-time name", names)
			}
		})
	}
}

func TestDrain_CaptureSmallClockSkew_KeepsCreatedAt(t *testing.T) {
	drainTime := time.Date(2026, 12, 9, 14, 30, 0, 0, time.Local)
	ahead := drainTime.Add(2 * time.Minute) // phone/Worker clock slightly ahead
	names, _ := drainAt(t, drainTime, remotequeue.Task{
		ID: "qi-cccccccc", Text: "idea", Kind: "capture", CreatedAt: ahead.Unix(),
	})
	if len(names) != 1 || names[0] != "2026-12-09-143200.md" {
		t.Fatalf("inbox files = %v, want created_at name within skew", names)
	}
}

func TestDrain_CapturesSameSecond_BothKept(t *testing.T) {
	captured := time.Date(2026, 12, 7, 9, 0, 7, 0, time.Local)
	names, _ := drainAt(t, captured.Add(48*time.Hour),
		remotequeue.Task{ID: "qi-aaaaaaaa", Text: "first", Kind: "capture", CreatedAt: captured.Unix()},
		remotequeue.Task{ID: "qi-bbbbbbbb", Text: "second", Kind: "capture", CreatedAt: captured.Unix()},
	)
	if len(names) != 2 {
		t.Fatalf("want 2 inbox files for same-second captures, got %v", names)
	}
	for _, n := range names {
		if !strings.HasPrefix(n, "2026-12-07-090007") {
			t.Errorf("file %q not named for capture time", n)
		}
	}
}

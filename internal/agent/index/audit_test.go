package index

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

func TestPathsUnderIsCaseSensitive(t *testing.T) {
	ctx := context.Background()
	idx, err := Open(ctx, filepath.Join(t.TempDir(), "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()
	when := time.Unix(1700000000, 123456789).UTC()
	for _, p := range []string{"/home/Foo/a.txt", "/home/foo/b.txt"} {
		if err := idx.Put(ctx, FileState{Path: p, Size: 1, ModTime: when, Digest: "x", Chunks: []string{"c"}}, 1); err != nil {
			t.Fatal(err)
		}
	}
	got, err := idx.PathsUnder(ctx, "/home/Foo")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0] != "/home/Foo/a.txt" {
		t.Fatalf("PathsUnder matched a different folder: %v", got)
	}
	// Sub-second mtime: same second, different nanoseconds is a change.
	if _, ok := idx.Unchanged(ctx, "/home/Foo/a.txt", 1, when.Add(time.Millisecond), 0); ok {
		t.Fatal("same-second edit was treated as unchanged")
	}
	if _, ok := idx.Unchanged(ctx, "/home/Foo/a.txt", 1, when, 0); !ok {
		t.Fatal("identical mtime treated as changed")
	}
}

// A Windows drive path must become file:///C:/... — escaping it whole
// (file:C%3A%5C...) makes SQLite reject the DSN, which broke every agent
// backup on Windows.
func TestSQLiteFileDSNWindowsDrivePath(t *testing.T) {
	got := sqliteFileDSN(`C:\Users\me\state dir\index.db`, "_pragma=journal_mode(WAL)")
	// On Unix the backslashes are filename characters, so only assert the
	// drive-letter shape when the separator conversion applies.
	if filepath.Separator == '\\' {
		want := "file:///C:/Users/me/state%20dir/index.db?_pragma=journal_mode(WAL)"
		if got != want {
			t.Fatalf("sqliteFileDSN = %q, want %q", got, want)
		}
	}
	if got := sqliteFileDSN("/tmp/a?b#c/index.db", "x=1"); got != "file:///tmp/a%3Fb%23c/index.db?x=1" {
		t.Fatalf("sqliteFileDSN metacharacters = %q", got)
	}
}

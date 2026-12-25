package restore

import "testing"

func TestSafeJoinRejectsReservedComponents(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"CON/file.txt", "docs/NUL.txt", "docs/file.txt ", "docs/file."} {
		if _, err := safeJoin(root, name); err == nil {
			t.Errorf("%q was accepted", name)
		}
	}
	if _, err := safeJoin(root, "docs/notes.txt"); err != nil {
		t.Errorf("ordinary path rejected: %v", err)
	}
}

func TestRelativeNameRejectsOutsidePrefix(t *testing.T) {
	if _, ok := relativeName("Documents2/secret.txt", "Documents"); ok {
		t.Fatal("entry outside the requested prefix was accepted")
	}
	if rel, ok := relativeName("Documents/a.txt", "Documents"); !ok || rel != "a.txt" {
		t.Fatalf("rel=%q ok=%v", rel, ok)
	}
}

func TestShortDigestDoesNotPanic(t *testing.T) {
	if shortDigest("ab") != "ab" {
		t.Fatal("short digest mangled")
	}
}

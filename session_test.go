package main

import (
	"net/url"
	"path/filepath"
	"strings"
	"testing"
)

func TestSessionDatabaseURIPath(t *testing.T) {
	for _, test := range []struct{ path, want string }{
		{"/var/lib/RingMeow #1/state/session.db", "file:///var/lib/RingMeow%20%231/state/session.db"},
		{"/var/lib/whatssip/state/session.db", "file:///var/lib/whatssip/state/session.db"},
	} {
		u := url.URL{Scheme: "file", Path: test.path}
		if got := u.String(); got != test.want {
			t.Errorf("file URI for %q = %q, want %q", test.path, got, test.want)
		}
	}
}

func TestCallerFilesOnFreshDatabase(t *testing.T) {
	root := t.TempDir()
	db, err := openSessionDB(filepath.Join(root, "session.db"), strings.Repeat("1234", 16))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := restoreCallerFiles(t.Context(), db, root); err != nil {
		t.Fatalf("startup without a staged caller-list restore: %v", err)
	}
	for _, name := range []string{"allowlist.json", "blocklist.json"} {
		list, err := loadAllowList(filepath.Join(root, name))
		if err != nil || len(list) != 0 {
			t.Fatalf("fresh %s: got %d callers, error %v", name, len(list), err)
		}
	}
}

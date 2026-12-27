package main

import (
	"os"
	"strings"
	"testing"
)

// After an update signs the admin out, signing in leads to the main
// Dashboard if the new version is running ("What's new" is there), or to
// Software updates if it is not (the reason is there).
func TestSignInAfterUpdateLeadsToWhatsNewOrUpdates(t *testing.T) {
	saved := appVersion
	t.Cleanup(func() { appVersion = saved })
	// Installed packages carry the package revision (1.0.32-1); a build
	// without it has the bare version. Both must work (Codex).
	for _, tc := range []struct{ running, view, want string }{
		{"1.0.32-1", "updated-from-1-0-31-1", "/"},         // the update installed
		{"1.0.32-1", "updated-from-1-0-32-1", "/#updates"}, // same version: show why
		{"1.0.32-2", "updated-from-1-0-32-1", "/"},         // a new package revision installed
		{"1.0.32", "updated-from-1-0-31", "/"},
		{"1.0.32", "updated-from-1-0-32", "/#updates"},
		{"1.0.32-1", "updated-from-1-0-32", "/"},
		{"1.0.32-1", "updated-from-", "/"},
		{"1.0.32-1", "updates", "/#updates"},
		{"1.0.32-1", "call-history", "/#call-history"},
		{"1.0.32-1", "", "/"},
		{"1.0.32-1", "Updated-from-1-0-32-1", "/"},
		{"1.0.32-1", "updated-from-1.0.32-1", "/"}, // dots are never accepted in a section name
	} {
		appVersion = tc.running
		if got := signInDestination(tc.view); got != tc.want {
			t.Errorf("running %s: signInDestination(%q) = %q, want %q", tc.running, tc.view, got, tc.want)
		}
	}
	// The page's own encoding, as dashboard.js does it, leads back to
	// Software updates while the same version is running.
	for _, version := range []string{"1.0.32-1", "1.0.32", "1.0.100-12"} {
		appVersion = version
		page := "updated-from-" + strings.ReplaceAll(version, ".", "-")
		if got := signInDestination(page); got != "/#updates" {
			t.Errorf("running %s, page sent %q: got %q, want /#updates", version, page, got)
		}
	}
	js, err := os.ReadFile("admin_assets/dashboard.js")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`function afterUpdateSignIn() {`,
		`document.getElementById("update-progress")?.dataset.version || "").replace(/\./g, "-")`,
		`"updated-from-" + from : "updates"`,
		`window.setTimeout(() => window.location.replace(afterUpdateSignIn()), 2500);`,
	} {
		if !strings.Contains(string(js), want) {
			t.Errorf("dashboard.js is missing %s", want)
		}
	}
	if strings.Contains(string(js), `view=updates"`) {
		t.Error("dashboard.js still sends every update sign-in to Software updates")
	}
}

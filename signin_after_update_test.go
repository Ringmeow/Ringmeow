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
	appVersion = "1.0.32"
	for view, want := range map[string]string{
		"updated-from-1-0-31": "/",         // the update installed
		"updated-from-1-0-32": "/#updates", // still the same version: show why
		"updated-from-":       "/",         // no version: a different one is running
		"updates":             "/#updates", // an older page, or signed out on that section
		"call-history":        "/#call-history",
		"":                    "/",
		"Updated-from-1-0-31": "/",
		"updated-from-1.0.31": "/", // dots are never accepted in a section name
	} {
		if got := signInDestination(view); got != want {
			t.Errorf("signInDestination(%q) = %q, want %q", view, got, want)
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

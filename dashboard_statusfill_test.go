package main

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// Safari on iPhone (iOS 26 and later) colours the clock area only from a
// fixed element at the very top of the window that can be clicked and has a
// solid background. A pseudo-element of the body doesn't count, so the
// Dashboard needs a real element there, above the top bar but never over it.
func TestDashboardHasRealTopStripForIPhone(t *testing.T) {
	html, err := os.ReadFile("admin_assets/dashboard.html")
	if err != nil {
		t.Fatal(err)
	}
	body := `class="dashboard-page"{{end}}>` + "\n" + `  {{if not (or .PasswordChanged .NextAddress)}}<div class="status-fill" aria-hidden="true"></div>{{end}}` + "\n" + `  <header class="top">`
	if !strings.Contains(string(html), body) {
		t.Fatal("the status-fill strip must be the first thing in a Dashboard page's body, before the top bar")
	}
	css, err := os.ReadFile("admin_assets/dashboard.css")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		".dashboard-page > .top { position: sticky; top: 12px;",
		".dashboard-page > .status-fill { position: fixed; z-index: 11; top: 0; left: 0; right: 0; height: 12px; background-color: #fff8e6;",
		".dashboard-page > .top { top: 8px;",
		".dashboard-page > .status-fill { height: 8px; }",
	} {
		if !strings.Contains(string(css), want) {
			t.Errorf("dashboard.css is missing %q (the strip must cover exactly the gap above the top bar)", want)
		}
	}
	// Every rule for the strip, including the phone one, must leave it
	// clickable: Safari ignores elements that don't take clicks.
	rules := regexp.MustCompile(`(?m)^\s*\.dashboard-page > \.status-fill \{[^}]*\}`).FindAllString(string(css), -1)
	if len(rules) != 2 {
		t.Fatalf("want 2 status-fill rules (window and phones), got %d", len(rules))
	}
	for _, rule := range rules {
		if strings.Contains(rule, "pointer-events") {
			t.Errorf("the strip must take clicks: %s", strings.TrimSpace(rule))
		}
	}
	if strings.Contains(string(css), "top: -120px") {
		t.Error("1.0.30's stretched strip must stay undone")
	}
}

// On phones the open menu must drop down under the top bar wherever the page
// is scrolled to; in the page it opened off the screen after scrolling down.
func TestPhoneMenuOpensUnderTheTopBar(t *testing.T) {
	css, err := os.ReadFile("admin_assets/dashboard.css")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(css), ".dashboard-page > .dashboard-sidebar.open { position: fixed; z-index: 12; top: var(--menu-top, 76px);") {
		t.Error("the open phone menu must be fixed just under the top bar")
	}
	js, err := os.ReadFile("admin_assets/dashboard.js")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(js), `menu.style.setProperty("--menu-top", Math.round(bar.getBoundingClientRect().bottom + 8) + "px")`) {
		t.Error("dashboard.js must set --menu-top from the top bar when the menu opens")
	}
	for _, want := range []string{`window.addEventListener("resize", replaceOpenMenu)`, `new ResizeObserver(replaceOpenMenu).observe(bar)`} {
		if !strings.Contains(string(js), want) {
			t.Errorf("the open menu must follow the top bar when sizes change: missing %s", want)
		}
	}
}

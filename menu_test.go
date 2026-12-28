package main

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestSimpleMenu(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	db, err := openSessionDB(path, strings.Repeat("a1", 32))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	passwords, err := loadAdminPasswords(t.Context(), db, "", "6001", "admin password for the menu test", "shared SIP password for the menu")
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	registerMenu(mux, passwords, func(w http.ResponseWriter, _ *http.Request, code int, _ string, _ bool, _ ...string) {
		w.WriteHeader(code)
	})
	post := func(form url.Values) int {
		r := httptest.NewRequest("POST", "/menu", nil)
		r.PostForm = form
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		return w.Code
	}
	// menu is the pages a visitor sees in the menu.
	menu := func() string {
		t.Helper()
		var page strings.Builder
		v := passwords.snapshot()
		if err := dashboardTemplate.Execute(&page, dashboardView{Menu: v.Menu, CanBackup: true, CanScheduleUpdates: true, SIPAddress: "192.0.2.1"}); err != nil {
			t.Fatal(err)
		}
		html := page.String()
		side := html[strings.Index(html, `<aside class="dashboard-sidebar`):strings.Index(html, "</aside>")]
		simple := strings.HasPrefix(side, `<aside class="dashboard-sidebar simple"`)
		var shown []string
		all := regexp.MustCompile(`<a href="#([a-z-]+)"( data-extra)?`).FindAllStringSubmatch(side, -1)
		for _, link := range all {
			if link[1] != "overview" && link[1] != "menu" && (!simple || link[2] == "") {
				shown = append(shown, link[1])
			}
		}
		// Every page that can be chosen is in the menu, and the other way round.
		if len(all) != len(menuPages)+2 {
			t.Fatalf("%d links for %d pages", len(all), len(menuPages))
		}
		for _, page := range menuPages {
			if !strings.Contains(side, `<a href="#`+page.ID+`"`) || !strings.Contains(html, `data-dashboard-view="`+page.ID+`"`) {
				t.Fatal("no such page:", page.ID)
			}
		}
		return strings.Join(shown, " ")
	}
	everything := menu()
	if !strings.Contains(everything, "log") || !strings.Contains(everything, "webhook") {
		t.Fatal("an existing installation does not see everything:", everything)
	}
	if code := post(url.Values{"simple": {"yes"}, "quiet": {"yes"}}); code != http.StatusNoContent {
		t.Fatal(code)
	}
	if got := menu(); got != "call-history voicemail callers dnd-all help" {
		t.Fatal(got)
	}
	// Your own choice, without a page that does not exist.
	if code := post(url.Values{"simple": {"yes"}, "choose": {"yes"}, "page": {"alerts", "voicemail", "nonsense"}}); code != http.StatusOK {
		t.Fatal(code)
	}
	if got := menu(); got != "voicemail alerts" {
		t.Fatal(got)
	}
	// Advanced shows everything again and remembers the choice.
	if code := post(url.Values{"simple": {"no"}}); code != http.StatusSeeOther {
		t.Fatal(code)
	}
	if got := menu(); got != everything {
		t.Fatal(got)
	}
	post(url.Values{"simple": {"yes"}})
	if got := menu(); got != "voicemail alerts" {
		t.Fatal("the choice was forgotten:", got)
	}
	// Choosing none leaves the main page.
	post(url.Values{"simple": {"yes"}, "choose": {"yes"}})
	if got := menu(); got != "" {
		t.Fatal(got)
	}
}

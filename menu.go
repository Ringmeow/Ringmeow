package main

import (
	"net/http"
	"slices"
)

// Once everything is set up, most people need only a few pages. The simple
// view leaves the others out of the menu until Advanced is turned on. It is
// only a tidier menu, not protection: every page still opens from a link,
// and a problem is always shown with a link to the page that fixes it.
type menuSettings struct {
	Simple bool     `json:",omitempty"`
	Chosen bool     `json:",omitempty"` // Pages was chosen; otherwise the usual ones
	Pages  []string `json:",omitempty"` // replaced, never changed
	Offer  bool     `json:",omitempty"` // a new installation is asked once
}

type menuPage struct{ ID, Name string }

// menuPages are the pages that can be left out, in the menu's order. The
// main page always stays.
var menuPages = []menuPage{
	{"call-history", "Call history"}, {"voicemail", "Voicemail"}, {"callers", "Call forwarding"},
	{"pairing", "WhatsApp accounts"}, {"outgoing", "Outgoing calls"}, {"dnd-all", "Do Not Disturb"},
	{"alerts", "Alerts"}, {"webhook", "Webhook for calls"}, {"sip-setup", "Phones"},
	{"passwords", "Passwords"}, {"connection", "Connection & ports"}, {"updates", "Software updates"},
	{"backup", "Backup & restore"}, {"system", "System"}, {"log", "Log"}, {"help", "Help"}, {"about", "About"},
}

var usualMenuPages = []string{"call-history", "voicemail", "callers", "dnd-all", "help"}

func (m menuSettings) Shows(page string) bool {
	if !m.Chosen {
		return slices.Contains(usualMenuPages, page)
	}
	return slices.Contains(m.Pages, page)
}

// ShowsAny is for a heading in the menu, which goes with its last page.
func (m menuSettings) ShowsAny(pages ...string) bool { return slices.ContainsFunc(pages, m.Shows) }

func (v dashboardView) MenuPages() []menuPage { return menuPages }

// registerMenu saves the choice. It changes nothing but the menu, so being
// signed in is enough.
func registerMenu(mux *http.ServeMux, passwords *adminPasswords, render func(http.ResponseWriter, *http.Request, int, string, bool, ...string)) {
	mux.HandleFunc("POST /menu", func(w http.ResponseWriter, r *http.Request) {
		simple := r.PostForm.Get("simple") == "yes"
		choose := r.PostForm.Get("choose") == "yes"
		usual := r.PostForm.Get("usual") == "yes"
		var pages []string
		for _, page := range menuPages {
			if slices.Contains(r.PostForm["page"], page.ID) {
				pages = append(pages, page.ID)
			}
		}
		if err := passwords.update(r.Context(), func(v *passwordValues) {
			v.Menu.Offer = false
			if usual { // the view stays as it is
				v.Menu.Chosen, v.Menu.Pages = false, nil
				return
			}
			v.Menu.Simple = simple
			if choose {
				v.Menu.Chosen, v.Menu.Pages = true, pages
			}
		}); err != nil {
			render(w, r, http.StatusInternalServerError, "The menu could not be saved. Try again.", false)
			return
		}
		switch {
		case r.PostForm.Get("quiet") == "yes": // the button in the menu, which changes the page itself
			w.WriteHeader(http.StatusNoContent)
		case usual:
			render(w, r, http.StatusOK, "The simple view has its usual pages again.", false)
		case choose && simple:
			render(w, r, http.StatusOK, "The menu now shows the pages you chose. Turn on Advanced to see everything.", false)
		case choose:
			render(w, r, http.StatusOK, "Your pages are saved. The menu shows everything until you turn Advanced off.", false)
		default:
			http.Redirect(w, r, "/", http.StatusSeeOther)
		}
	})
}

// routes.go — HTTP route registration
// -----------------------------------
// Keeps endpoint wiring out of main() so startup logic stays compact.

package main

import "net/http"

func registerRoutes(srv *Server) *http.ServeMux {
	mux := http.NewServeMux()

	mux.HandleFunc("/api/state", srv.handleGetState)
	mux.HandleFunc("/api/adventurers", srv.handleGetAdventurers)
	// Specific sub-routes registered before the trailing-slash catch-all
	// so Go 1.22 pattern matching resolves them correctly.
	mux.HandleFunc("/api/adventurers/{id}/hire", srv.handleHireAdventurer)
	mux.HandleFunc("/api/adventurers/{id}/fire", srv.handleFireAdventurer)
	mux.HandleFunc("/api/adventurers/{id}/flush-mp", srv.handleFlushMP)
	mux.HandleFunc("/api/adventurers/{id}/flush-gold", srv.handleFlushGold)
	mux.HandleFunc("/api/adventurers/", srv.handlePatchAdventurer)
	mux.HandleFunc("/api/templates", srv.handleGetTemplates)
	mux.HandleFunc("/api/missions", srv.handlePostMissions)
	mux.Handle("/", staticHandler())

	return mux
}

// staticHandler serves client files and disables caching for the core UI files
// so browser refreshes always fetch the newest frontend changes.
func staticHandler() http.Handler {
	fileServer := http.FileServer(http.Dir("./client"))
	noCachePaths := map[string]bool{
		"/":                true,
		"/index.html":      true,
		"/style.css":       true,
		"/adventurer.html": true,
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if noCachePaths[r.URL.Path] {
			w.Header().Set("Cache-Control", "no-store, no-cache, must-revalidate")
			w.Header().Set("Pragma", "no-cache")
			w.Header().Set("Expires", "0")
		}
		fileServer.ServeHTTP(w, r)
	})
}

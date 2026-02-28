// guild_http.go — Guild/adventurer HTTP handlers
// -----------------------------------------------
// Keeps roster and adventurer action endpoints out of main().

package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
)

// GET /api/adventurers
// Returns only rostered adventurers (hired OR wandering, alive).
// Dead and pool adventurers are excluded — the frontend only needs the roster.
func (s *Server) handleGetAdventurers(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()

	advs, err := loadRosteredAdventurers(s.db)
	if err != nil {
		http.Error(w, "failed to load adventurers", http.StatusInternalServerError)
		return
	}
	if advs == nil {
		advs = []Adventurer{}
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(advs)
}

// PATCH /api/adventurers/{id}
// Body: {"guild_rank": "iron"} and/or {"party_role": "tank"}
func (s *Server) handlePatchAdventurer(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPatch {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	// Extract string ID from URL — now a string like "A001", not an integer.
	id := r.PathValue("id")
	if id == "" {
		id = r.URL.Path[len("/api/adventurers/"):]
	}
	if id == "" {
		http.Error(w, "adventurer id required", http.StatusBadRequest)
		return
	}

	var body struct {
		GuildRank *string `json:"guild_rank"`
		PartyRole *string `json:"party_role"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	adv, err := loadAdventurerByID(s.db, id)
	if err != nil {
		http.Error(w, "adventurer not found", http.StatusNotFound)
		return
	}

	if body.GuildRank != nil {
		normalizedRank := strings.ToLower(strings.TrimSpace(*body.GuildRank))
		if !validGuildRanks[normalizedRank] {
			http.Error(w, "invalid guild_rank", http.StatusBadRequest)
			return
		}
		adv.GuildRank = normalizedRank
	}
	if body.PartyRole != nil {
		if !validPartyRoles[*body.PartyRole] {
			http.Error(w, "invalid party_role", http.StatusBadRequest)
			return
		}
		adv.PartyRole = *body.PartyRole
	}

	if err := updateAdventurerRankAndRole(s.db, id, adv.GuildRank, adv.PartyRole); err != nil {
		if errors.Is(err, ErrRankDowngrade) {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		http.Error(w, "failed to update adventurer", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(adv)
}

// POST /api/adventurers/{id}/hire
// Hires a wandering adventurer — clears their wander timer, commits them to the guild.
func (s *Server) handleHireAdventurer(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	id := r.PathValue("id")
	if id == "" {
		// Fallback: extract from path manually e.g. /api/adventurers/A001/hire.
		path := r.URL.Path
		parts := strings.Split(strings.TrimPrefix(path, "/api/adventurers/"), "/")
		if len(parts) >= 1 {
			id = parts[0]
		}
	}
	if id == "" {
		http.Error(w, "adventurer id required", http.StatusBadRequest)
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if err := HireAdventurer(s.db, id); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	adv, err := loadAdventurerByID(s.db, id)
	if err != nil {
		http.Error(w, "hired but failed to reload", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(adv)
}

// POST /api/adventurers/{id}/fire
// Fires a hired adventurer — they become ronin and will wander off eventually.
func (s *Server) handleFireAdventurer(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	id := r.PathValue("id")
	if id == "" {
		path := r.URL.Path
		parts := strings.Split(strings.TrimPrefix(path, "/api/adventurers/"), "/")
		if len(parts) >= 1 {
			id = parts[0]
		}
	}
	if id == "" {
		http.Error(w, "adventurer id required", http.StatusBadRequest)
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if err := FireAdventurer(s.db, id); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	adv, err := loadAdventurerByID(s.db, id)
	if err != nil {
		http.Error(w, "fired but failed to reload", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(adv)
}

// POST /api/adventurers/{id}/flush-mp
// Converts adventurer MP into HP at 1:1, capped at max HP.
func (s *Server) handleFlushMP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	id := r.PathValue("id")
	if id == "" {
		path := r.URL.Path
		parts := strings.Split(strings.TrimPrefix(path, "/api/adventurers/"), "/")
		if len(parts) >= 1 {
			id = parts[0]
		}
	}
	if id == "" {
		http.Error(w, "adventurer id required", http.StatusBadRequest)
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if err := FlushMPToHP(s.db, id); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	adv, err := loadAdventurerByID(s.db, id)
	if err != nil {
		http.Error(w, "flushed MP but failed to reload", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(adv)
}

// POST /api/adventurers/{id}/flush-gold
// Converts guild gold into HP at 1g:10hp, capped at max HP.
func (s *Server) handleFlushGold(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	id := r.PathValue("id")
	if id == "" {
		path := r.URL.Path
		parts := strings.Split(strings.TrimPrefix(path, "/api/adventurers/"), "/")
		if len(parts) >= 1 {
			id = parts[0]
		}
	}
	if id == "" {
		http.Error(w, "adventurer id required", http.StatusBadRequest)
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if err := FlushGoldToHP(s.db, id); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	adv, err := loadAdventurerByID(s.db, id)
	if err != nil {
		http.Error(w, "flushed gold but failed to reload", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(adv)
}

// Valid values for guildmaster-controlled fields.
var validGuildRanks = map[string]bool{
	"wood": true, "iron": true, "copper": true, "silver": true,
	"gold": true, "platinum": true, "hero": true,
}

var validPartyRoles = map[string]bool{
	"solo": true, "tank": true, "fighter": true,
	"ranger": true, "caster": true, "healer": true,
}

// mission.go — Mission system for Isekai Guild Master
// ----------------------------------------------------
// This file owns mission templates, mission creation, mission resolution,
// and mission-board API handlers.

package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	// Number of mission offers visible on the board at once.
	MissionBoardSlotCount = int64(3)
	// Real-time seconds until an emptied slot refills.
	// Example: "15d20+150" => 165..450 seconds.
	MissionBoardRefillExpr = "15d20+150"
)

// MissionTemplate is loaded from missions.csv and stored in the DB.
// TimeExpr, GoldExpr, and BaddieCount are dice expressions rolled at
// mission creation time.
type MissionTemplate struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description"`
	TimeExpr    string `json:"time_expr"`    // e.g. "10d20" → duration in seconds
	BaddieID    string `json:"baddie_id"`    // FK → baddies.id
	BaddieCount string `json:"baddie_count"` // e.g. "1d4+2"
	GoldExpr    string `json:"gold_expr"`    // e.g. "1d20"
	LootTier    string `json:"loot_tier"`    // derived rank: wood/iron/copper/silver/gold/platinum/hero
}

// MissionInstance is one running or completed mission.
// AdventurerIDs and CombatLog are stored as JSON in the DB.
type MissionInstance struct {
	ID            int64    `json:"id"`
	TemplateID    string   `json:"template_id"`
	StartedAt     int64    `json:"started_at"`
	EndsAt        int64    `json:"ends_at"`
	Completed     bool     `json:"completed"`
	OfferSlotID   int64    `json:"offer_slot_id,omitempty"`
	AdventurerIDs []string `json:"adventurer_ids"`
	GoldReward    int64    `json:"gold_reward"` // rolled at creation
	Result        string   `json:"result"`      // pending / victory / defeat
	CombatLog     []string `json:"combat_log"`  // human-readable round log
}

// MissionBoardSlot is the internal DB state for one board slot.
type MissionBoardSlot struct {
	SlotID     int64
	TemplateID string
	Locked     bool
	RefillAt   int64
}

// MissionBoardEntry is returned by GET /api/templates.
// It keeps the old template fields for UI compatibility, plus slot metadata.
type MissionBoardEntry struct {
	SlotID   int64 `json:"slot_id"`
	Locked   bool  `json:"locked"`
	RefillAt int64 `json:"refill_at"`

	ID          string `json:"id"`          // template_id when populated; empty when slot is refilling
	Name        string `json:"name"`        // from mission template
	Description string `json:"description"` // from mission template
	TimeExpr    string `json:"time_expr"`   // from mission template
	BaddieID    string `json:"baddie_id"`   // from mission template
	BaddieCount string `json:"baddie_count"`
	GoldExpr    string `json:"gold_expr"`
	LootTier    string `json:"loot_tier"`
	Rank        string `json:"rank"`
}

// APIState is returned by GET /api/state.
// It includes global guild counters plus mission instances.
type APIState struct {
	NowUnix  int64             `json:"now_unix"`
	Gold     int64             `json:"gold"`
	Ticks    int64             `json:"ticks"`
	Missions []MissionInstance `json:"missions"`
}

// seedMissionTemplates reads missions.csv and upserts each row.
// Expected columns: missionID,Name,Description,time,baddieID,baddie_count,gold,loot_tier
func (s *Server) seedMissionTemplates(path string) error {
	records, err := readCSV(path)
	if err != nil {
		return err
	}

	for i, rec := range records {
		if len(rec) < 8 {
			log.Printf("seedMissionTemplates: row %d has %d fields (need 8), skipping", i+2, len(rec))
			continue
		}
		t := MissionTemplate{
			ID:          strings.TrimSpace(rec[0]),
			Name:        rec[1],
			Description: rec[2],
			TimeExpr:    strings.TrimSpace(rec[3]),
			BaddieID:    strings.TrimSpace(rec[4]),
			BaddieCount: strings.TrimSpace(rec[5]),
			GoldExpr:    strings.TrimSpace(rec[6]),
			LootTier:    strings.TrimSpace(rec[7]),
		}
		if err := upsertMissionTemplate(s.db, t); err != nil {
			log.Printf("seedMissionTemplates: %v", err)
		}
	}
	return nil
}

// initMissionBoard ensures the slot rows exist and fills all empty startup slots.
func (s *Server) initMissionBoard() error {
	if err := ensureMissionBoardSlots(s.db, MissionBoardSlotCount); err != nil {
		return err
	}
	// On startup, fill any empty slots that are not currently waiting on a timer.
	return s.fillMissionBoardSlots(time.Now().Unix(), true)
}

// fillMissionBoardSlots populates eligible empty slots with random mission templates.
// If includeNoTimerSlots is false, only expired refill timers are filled.
func (s *Server) fillMissionBoardSlots(now int64, includeNoTimerSlots bool) error {
	slots, err := loadMissionBoardSlots(s.db)
	if err != nil {
		return err
	}

	for _, slot := range slots {
		if slot.TemplateID != "" || slot.Locked {
			continue
		}
		if slot.RefillAt > now {
			continue
		}
		if slot.RefillAt == 0 && !includeNoTimerSlots {
			continue
		}

		templateID, err := pickRandomMissionTemplateID(s.db)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			return err
		}
		if err := setMissionBoardSlotTemplate(s.db, slot.SlotID, templateID); err != nil {
			return err
		}
		log.Printf("mission-board: slot %d populated with %s", slot.SlotID, templateID)
	}

	return nil
}

func (s *Server) loadMissionBoardEntries() ([]MissionBoardEntry, error) {
	slots, err := loadMissionBoardSlots(s.db)
	if err != nil {
		return nil, err
	}

	entries := make([]MissionBoardEntry, 0, len(slots))
	for _, slot := range slots {
		entry := MissionBoardEntry{
			SlotID:   slot.SlotID,
			Locked:   slot.Locked,
			RefillAt: slot.RefillAt,
		}
		if slot.TemplateID != "" {
			tmpl, err := loadMissionTemplateByID(s.db, slot.TemplateID)
			if err != nil {
				log.Printf("mission-board: missing template %s for slot %d: %v",
					slot.TemplateID, slot.SlotID, err)
			} else {
				entry.ID = tmpl.ID
				entry.Name = tmpl.Name
				entry.Description = tmpl.Description
				entry.TimeExpr = tmpl.TimeExpr
				entry.BaddieID = tmpl.BaddieID
				entry.BaddieCount = tmpl.BaddieCount
				entry.GoldExpr = tmpl.GoldExpr
				entry.LootTier = tmpl.LootTier
				entry.Rank = tmpl.LootTier
			}
		}
		entries = append(entries, entry)
	}

	return entries, nil
}

var missionRankBuckets = []string{
	"wood",
	"iron",
	"copper",
	"silver",
	"gold",
	"platinum",
	"hero",
}

type missionScoreRow struct {
	TemplateID string
	Score      float64
}

// deriveAndPersistMissionRanks computes mission rank from:
// score = avg(baddie_count) * avg(baddie_damage),
// then buckets all templates into rank tiers by relative score position.
func (s *Server) deriveAndPersistMissionRanks() error {
	templates, err := loadAllMissionTemplates(s.db)
	if err != nil {
		return err
	}
	if len(templates) == 0 {
		return nil
	}

	baddies, err := loadAllBaddies(s.db)
	if err != nil {
		return err
	}

	baddieByID := make(map[string]Baddie, len(baddies))
	for _, b := range baddies {
		baddieByID[b.ID] = b
	}

	rows := make([]missionScoreRow, 0, len(templates))
	for _, t := range templates {
		countAvg := expectedDiceValue(t.BaddieCount)
		damageAvg := 0.0
		if b, ok := baddieByID[t.BaddieID]; ok {
			damageAvg = expectedDiceValue(b.Damage)
		} else {
			log.Printf("mission-rank: template %s references unknown baddie %s", t.ID, t.BaddieID)
		}
		rows = append(rows, missionScoreRow{
			TemplateID: t.ID,
			Score:      countAvg * damageAvg,
		})
	}

	sort.Slice(rows, func(i, j int) bool {
		if rows[i].Score == rows[j].Score {
			return rows[i].TemplateID < rows[j].TemplateID
		}
		return rows[i].Score < rows[j].Score
	})

	n := len(rows)
	for i, row := range rows {
		bucket := 0
		if n > 1 {
			bucket = i * (len(missionRankBuckets) - 1) / (n - 1)
		}
		rank := missionRankBuckets[bucket]
		if err := updateMissionTemplateLootTier(s.db, row.TemplateID, rank); err != nil {
			return err
		}
	}

	log.Printf("mission-rank: computed ranks for %d templates", len(rows))
	return nil
}

// expectedDiceValue returns the deterministic mean of a dice expression used by
// RollDice, supporting: "N", "XdY", "XdY+K", "XdY-K".
func expectedDiceValue(expr string) float64 {
	expr = strings.TrimSpace(strings.ToLower(expr))
	if expr == "" {
		return 0
	}

	mod := int64(0)
	if idx := strings.LastIndexAny(expr, "+-"); idx > 0 {
		if m, err := strconv.ParseInt(expr[idx:], 10, 64); err == nil {
			mod = m
			expr = expr[:idx]
		}
	}

	if dIdx := strings.Index(expr, "d"); dIdx >= 0 {
		num, _ := strconv.ParseInt(strings.TrimSpace(expr[:dIdx]), 10, 64)
		sides, _ := strconv.ParseInt(strings.TrimSpace(expr[dIdx+1:]), 10, 64)
		if num < 1 {
			num = 1
		}
		if sides < 1 {
			return maxFloat64(0, float64(mod))
		}
		total := float64(num)*(float64(sides)+1)/2 + float64(mod)
		return maxFloat64(0, total)
	}

	val, _ := strconv.ParseInt(expr, 10, 64)
	return maxFloat64(0, float64(val+mod))
}

func maxFloat64(a, b float64) float64 {
	if a > b {
		return a
	}
	return b
}

func (s *Server) findOpenMissionSlotForTemplate(templateID string) (MissionBoardSlot, error) {
	slots, err := loadMissionBoardSlots(s.db)
	if err != nil {
		return MissionBoardSlot{}, err
	}
	for _, slot := range slots {
		if slot.TemplateID == templateID && !slot.Locked {
			return slot, nil
		}
	}
	return MissionBoardSlot{}, sql.ErrNoRows
}

// tickMissions resolves any mission instances that have reached their end time.
// Called by the main tick loop while the server mutex is held.
func (s *Server) tickMissions(now int64, gs *GuildState) error {
	// Refill any slot whose timer has elapsed.
	if err := s.fillMissionBoardSlots(now, false); err != nil {
		return err
	}

	missions, err := loadAllMissionInstances(s.db)
	if err != nil {
		return err
	}

	for _, m := range missions {
		if m.Completed || m.EndsAt > now {
			continue
		}

		// Load the party for this mission.
		var party []Adventurer
		for _, advID := range m.AdventurerIDs {
			adv, err := loadAdventurerByID(s.db, advID)
			if err != nil {
				log.Printf("tick: loadAdventurerByID %s: %v", advID, err)
				continue
			}
			party = append(party, adv)
		}

		// Load mission template + enemy definition.
		tmpl, err := loadMissionTemplateByID(s.db, m.TemplateID)
		if err != nil {
			log.Printf("tick: loadMissionTemplateByID %s: %v", m.TemplateID, err)
			continue
		}

		baddie, err := loadBaddieByID(s.db, tmpl.BaddieID)
		if err != nil {
			log.Printf("tick: loadBaddieByID %s: %v", tmpl.BaddieID, err)
			continue
		}

		result := ResolveCombat(party, baddie, tmpl.BaddieCount)

		outcome := "victory"
		if !result.Victory {
			outcome = "defeat"
		}
		if err := completeMissionInstance(s.db, m.ID, outcome, result.Log); err != nil {
			log.Printf("tick: completeMissionInstance %d: %v", m.ID, err)
			continue
		}
		// Completed slot is removed from board and starts a refill timer.
		if m.OfferSlotID > 0 {
			delay := RollDice(MissionBoardRefillExpr)
			refillAt := now + delay
			if err := clearMissionBoardSlotForRefill(s.db, m.OfferSlotID, refillAt); err != nil {
				log.Printf("tick: clearMissionBoardSlotForRefill slot=%d: %v", m.OfferSlotID, err)
			} else {
				log.Printf("mission-board: slot %d emptied, refilling in %ds", m.OfferSlotID, delay)
			}
		}

		// Award gold only on victory.
		if result.Victory {
			gs.Gold += m.GoldReward
		}

		// Write each adventurer's post-combat state back to the DB.
		// Survivors get their post-combat state, XP, and any level-up progression.
		for _, adv := range result.Survivors {
			// XP is awarded on victory to survivors only.
			if result.Victory {
				before := adv.Level
				adv = applyMissionXPAndLevelUps(adv, baddie.Level)
				if adv.Level > before {
					log.Printf("mission: %s (%s) leveled to %d", adv.Name, adv.ID, adv.Level)
				}
			}

			if err := updateAdventurerProgressAfterMission(s.db, adv, StatusAvailable); err != nil {
				log.Printf("tick: updateAdventurerProgressAfterMission %s: %v", adv.ID, err)
				continue
			}
			// Notify guild.go — resets wander timer for unhired survivors.
			OnMissionComplete(s.db, adv)
		}

		// Adventurers who didn't make it into Survivors are dead (permadeath).
		survivorIDs := make(map[string]bool)
		for _, adv := range result.Survivors {
			survivorIDs[adv.ID] = true
		}
		for _, adv := range party {
			if !survivorIDs[adv.ID] {
				if err := updateAdventurerAfterCombat(s.db, adv.ID, 0, 0, StatusDead); err != nil {
					log.Printf("tick: mark dead %s: %v", adv.ID, err)
				}
			}
		}
	}

	return nil
}

// Level curve:
// threshold for level N is N * (N - 1) * 500, with level 1 starting at 0 XP.
func xpThresholdForLevel(level int64) int64 {
	if level <= 1 {
		return 0
	}
	return level * (level - 1) * 500
}

// applyMissionXPAndLevelUps applies mission XP and processes chained level-ups.
// XP gain is 100 * missionLevel (awarded to survivors on victory only).
func applyMissionXPAndLevelUps(adv Adventurer, missionLevel int64) Adventurer {
	if missionLevel < 0 {
		missionLevel = 0
	}
	adv.XP += missionLevel * 100

	// Handle multiple level-ups if one XP gain crosses several thresholds.
	for adv.XP >= xpThresholdForLevel(adv.Level+1) {
		adv.Level++

		// Re-roll all core traits first.
		adv.STR += RollDice("1d2-1")
		adv.DEX += RollDice("1d2-1")
		adv.CON += RollDice("1d2-1")
		adv.INT += RollDice("1d2-1")
		adv.WIS += RollDice("1d2-1")
		adv.CHA += RollDice("1d2-1")

		// Then recalculate max HP/MP from updated CON/WIS + new level.
		adv.BaseHP = (5 * adv.CON) + (adv.CON * adv.Level)
		adv.BaseMP = (10 * adv.WIS) + (adv.WIS * adv.Level)

		// Full restore on level-up.
		adv.CurrentHP = adv.BaseHP
		adv.CurrentMP = adv.BaseMP
	}

	return adv
}

// createMission validates the selected board slot, rolls duration/reward,
// locks the slot and adventurers, and inserts the mission instance row.
// All mission-start writes are atomic (single DB transaction).
func (s *Server) createMission(slotID int64, adventurerIDs []string) (MissionInstance, bool, string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if len(adventurerIDs) == 0 {
		return MissionInstance{}, false, "at least one adventurer required"
	}
	if dupID := missionDuplicateAdventurerID(adventurerIDs); dupID != "" {
		return MissionInstance{}, false, "duplicate adventurer id: " + dupID
	}

	tx, err := s.db.Begin()
	if err != nil {
		return MissionInstance{}, false, "internal error creating mission"
	}
	defer tx.Rollback()

	slot, err := loadMissionBoardSlotByIDTx(tx, slotID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return MissionInstance{}, false, "unknown mission slot"
		}
		return MissionInstance{}, false, "failed to load mission slot"
	}
	if slot.Locked {
		return MissionInstance{}, false, "mission is currently locked"
	}
	if slot.TemplateID == "" {
		if slot.RefillAt > time.Now().Unix() {
			return MissionInstance{}, false, "mission slot is refilling"
		}
		return MissionInstance{}, false, "mission slot is empty"
	}

	tmpl, err := loadMissionTemplateByIDTx(tx, slot.TemplateID)
	if err != nil {
		return MissionInstance{}, false, "mission template unavailable"
	}
	requiredRank := normalizeGuildRankOrWood(tmpl.LootTier)
	requiredRankValue := guildRankValue(requiredRank)

	// Validate all adventurers exist and are available.
	for _, id := range adventurerIDs {
		adv, err := loadAdventurerByIDTx(tx, id)
		if err != nil {
			return MissionInstance{}, false, "unknown adventurer: " + id
		}
		if adv.Status != StatusAvailable {
			return MissionInstance{}, false, adv.Name + " is not available"
		}
		if guildRankValue(adv.GuildRank) < requiredRankValue {
			return MissionInstance{}, false, adv.Name + " needs rank " + strings.ToUpper(requiredRank) + " or higher"
		}
	}

	// Lock the slot first so it can't be started twice.
	if err := setMissionBoardSlotLockedTx(tx, slotID, true); err != nil {
		return MissionInstance{}, false, "failed to lock mission slot"
	}

	// Roll duration and gold reward from template dice expressions.
	durationSec := RollDice(tmpl.TimeExpr)
	goldReward := RollDice(tmpl.GoldExpr)

	// Lock each adventurer.
	for _, id := range adventurerIDs {
		if err := setAdventurerStatusTx(tx, id, StatusOnMission); err != nil {
			return MissionInstance{}, false, "internal error locking adventurer " + id
		}
	}

	now := time.Now()
	inst := MissionInstance{
		TemplateID:    tmpl.ID,
		StartedAt:     now.Unix(),
		EndsAt:        now.Add(time.Duration(durationSec) * time.Second).Unix(),
		OfferSlotID:   slotID,
		AdventurerIDs: append([]string{}, adventurerIDs...),
		GoldReward:    goldReward,
		Result:        "pending",
	}

	if err := insertMissionInstanceTx(tx, &inst); err != nil {
		return MissionInstance{}, false, "internal error saving mission"
	}
	if err := tx.Commit(); err != nil {
		return MissionInstance{}, false, "internal error saving mission"
	}

	return inst, true, ""
}

func normalizeGuildRankOrWood(rank string) string {
	normalized := strings.ToLower(strings.TrimSpace(rank))
	if guildRankValue(normalized) < 0 {
		return "wood"
	}
	return normalized
}

func missionDuplicateAdventurerID(ids []string) string {
	seen := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		key := strings.TrimSpace(id)
		if _, ok := seen[key]; ok {
			return key
		}
		seen[key] = struct{}{}
	}
	return ""
}

// GET /api/templates — mission board slots + current offers.
func (s *Server) handleGetTemplates(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()

	entries, err := s.loadMissionBoardEntries()
	if err != nil {
		http.Error(w, "failed to load mission board", http.StatusInternalServerError)
		return
	}
	if entries == nil {
		entries = []MissionBoardEntry{}
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(entries)
}

// GET /api/state
func (s *Server) handleGetState(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()

	gs, err := loadGuildState(s.db)
	if err != nil {
		http.Error(w, "failed to load state", http.StatusInternalServerError)
		return
	}

	missions, err := loadAllMissionInstances(s.db)
	if err != nil {
		http.Error(w, "failed to load missions", http.StatusInternalServerError)
		return
	}
	if missions == nil {
		missions = []MissionInstance{}
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(APIState{
		NowUnix:  time.Now().Unix(),
		Gold:     gs.Gold,
		Ticks:    gs.Ticks,
		Missions: missions,
	})
}

// POST /api/missions
// Preferred body: {"slot_id": 1, "adventurer_ids": ["A001", "A002"]}
// Legacy support:  {"template_id": "M001", "adventurer_ids": [...]}
func (s *Server) handlePostMissions(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req struct {
		SlotID        int64    `json:"slot_id"`
		TemplateID    string   `json:"template_id"`
		AdventurerIDs []string `json:"adventurer_ids"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	slotID := req.SlotID
	if slotID == 0 {
		if req.TemplateID == "" {
			http.Error(w, "slot_id required", http.StatusBadRequest)
			return
		}
		slot, err := s.findOpenMissionSlotForTemplate(req.TemplateID)
		if err != nil {
			http.Error(w, "no open mission slot for template_id", http.StatusBadRequest)
			return
		}
		slotID = slot.SlotID
	}

	inst, ok, msg := s.createMission(slotID, req.AdventurerIDs)
	if !ok {
		http.Error(w, msg, http.StatusBadRequest)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(inst)
}

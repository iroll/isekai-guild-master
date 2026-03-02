// guild.go — Roster management for Isekai Guild Master
// ------------------------------------------------------
// This file owns all logic around who is on the roster and why.
// It is called by the tick loop in main.go once per second.
//
// RESPONSIBILITIES:
//   - Slot filling: detecting open slots and spawning wandering adventurers
//   - Wander timers: expiring ronin who have overstayed their welcome
//   - Post-mission cleanup: resetting wander timers for returning unhired adventurers
//   - Daily upkeep: charging hired adventurer wages every in-game day
//   - Daily MP restore: fully restoring MP for resting adventurers
//   - Hire / Fire: DB writes triggered by HTTP handlers in guild_http.go
//
// ROSTER RULES:
//   MAX_ROSTER_SIZE = 4
//   A slot is "open" when rostered count < 4 (hired + wandering combined)
//   Only one fill timer runs at a time — slots fill one at a time
//   Fill timer expression: "30d20+300" → minimum 330s, max ~930s between spawns
//
// WANDER TIMER RULES:
//   - Starts fresh when an unhired adventurer first appears on the roster
//   - Pauses while the adventurer is on a mission (status = on_mission)
//   - Resets to a new roll when an unhired adventurer returns from a mission
//   - Cleared permanently when an adventurer is hired
//   - When it expires: adventurer vanishes from the roster (wander_expires_at = 0)
//
// ADVENTURER STATES (inferred from DB fields):
//   In pool (bench):  current_hp > 0, hired=0, wander_expires_at=0, status=available
//   Wandering:        current_hp > 0, hired=0, wander_expires_at>0, status=available
//   On mission (ronin): current_hp > 0, hired=0, wander_expires_at>0, status=on_mission
//   Hired:            current_hp > 0, hired=1, wander_expires_at=0, status=available|on_mission
//   Dead:             current_hp = 0  (regardless of other fields)

package main

import (
	"database/sql"
	"errors"
	"log"
	"strings"
	"time"
)

// MAX_ROSTER_SIZE is the maximum number of adventurers on the roster
// (hired + wandering combined) at any one time.
// Change this single constant if you ever want to expand the guild hall.
const MAX_ROSTER_SIZE = 4
const HiredUpkeepIntervalTicks int64 = 360

// WANDER_TIMER_EXPR is the dice expression rolled for both:
//
//	a) how long until the next slot fill fires
//	b) how long a newly spawned ronin will stick around
//
// Minimum value of "30d20+300" is 330 seconds (~5.5 min), max ~930 seconds (~15.5 min).
const WANDER_TIMER_EXPR = "30d20+300"

// TickGuild is called once per second by the tick loop in main.go.
// It handles all roster state transitions:
//  1. Expire any wandering adventurers whose timer has run out
//  2. Check if a pending slot fill timer has fired → spawn a new ronin
//  3. Check if there are open slots and no fill timer → start one
//  4. Charge hired-adventurer upkeep every 360 ticks (24 in-game hours)
//
// gs is passed by pointer so we can update NextSlotFillAt in place;
// main.go will persist it to the DB via saveGuildState after this returns.
func TickGuild(db *sql.DB, gs *GuildState) {
	now := time.Now().Unix()

	// ── Step 1: Expire wandering adventurers whose timer ran out ──────────
	// We only expire adventurers who are currently idle (available).
	// On-mission adventurers are handled in the mission completion path instead.
	expireWanderers(db, now)

	// ── Step 2: Check if the pending slot fill timer has fired ────────────
	if gs.NextSlotFillAt > 0 && now >= gs.NextSlotFillAt {
		// Timer fired — try to spawn a new wandering adventurer
		spawned := trySpawnRonin(db, now)
		if spawned {
			log.Printf("guild: new ronin appeared at the guild hall")
		}
		// Whether or not we spawned (pool might be empty), clear the timer.
		// The next check below will start a new one if slots are still open.
		gs.NextSlotFillAt = 0
	}

	// ── Step 3: Start a fill timer if slots are open and none is running ──
	if gs.NextSlotFillAt == 0 {
		count, err := countRosteredAdventurers(db)
		if err != nil {
			log.Printf("guild: countRosteredAdventurers: %v", err)
			return
		}
		if count < MAX_ROSTER_SIZE {
			// There's an open slot — schedule the next fill
			delay := RollDice(WANDER_TIMER_EXPR)
			gs.NextSlotFillAt = now + delay
			log.Printf("guild: open slot detected, next adventurer in %ds", delay)
		}
	}

	// ── Step 4: Daily upkeep for hired adventurers (every 360 ticks) ──────
	chargeHiredUpkeep(db, gs)

	// ── Step 5: Restore MP for resting adventurers (every 360 ticks) ──────
	restoreMPAtMidnight(db, gs)
}

// restoreMPAtMidnight restores all available (not-on-mission) adventurers to full MP.
// Runs at the same daily interval as upkeep (every 360 ticks = 24 in-game hours).
func restoreMPAtMidnight(db *sql.DB, gs *GuildState) {
	if gs.Ticks <= 0 || gs.Ticks%HiredUpkeepIntervalTicks != 0 {
		return
	}

	// Load all available adventurers (not on mission, not dead)
	rows, err := db.Query(`
		SELECT id, name, base_mp, current_mp
		FROM adventurers
		WHERE status = ?
		  AND current_hp > 0
		  AND current_mp < base_mp
	`, StatusAvailable)
	if err != nil {
		log.Printf("guild: restoreMPAtMidnight query: %v", err)
		return
	}
	defer rows.Close()

	// Collect adventurers to restore
	var toRestore []struct{ id, name string }
	for rows.Next() {
		var id, name string
		var baseMp, currentMp int64
		if err := rows.Scan(&id, &name, &baseMp, &currentMp); err != nil {
			log.Printf("guild: restoreMPAtMidnight scan: %v", err)
			continue
		}
		toRestore = append(toRestore, struct{ id, name string }{id, name})
	}
	rows.Close()

	// Restore each adventurer's MP to full
	restoredCount := 0
	for _, adv := range toRestore {
		if _, err := db.Exec(`
			UPDATE adventurers SET current_mp = base_mp WHERE id = ?
		`, adv.id); err != nil {
			log.Printf("guild: restore MP for %s (%s): %v", adv.name, adv.id, err)
			continue
		}
		restoredCount++
	}

	if restoredCount > 0 {
		day := gs.Ticks / HiredUpkeepIntervalTicks
		log.Printf("guild: midnight restore day %d restored_mp=%d adventurers", day, restoredCount)
	}
}

func chargeHiredUpkeep(db *sql.DB, gs *GuildState) {
	if gs.Ticks <= 0 || gs.Ticks%HiredUpkeepIntervalTicks != 0 {
		return
	}

	payroll, totalDue, err := loadHiredPayroll(db)
	if err != nil {
		log.Printf("guild: loadHiredPayroll: %v", err)
		return
	}
	if len(payroll) == 0 || totalDue <= 0 {
		return
	}

	day := gs.Ticks / HiredUpkeepIntervalTicks
	remainingGold := gs.Gold
	paid := int64(0)
	firstUnpaid := len(payroll)

	for i, p := range payroll {
		if remainingGold >= p.Due {
			remainingGold -= p.Due
			paid += p.Due
			continue
		}

		// Treasury is exhausted on the first unpaid paycheck.
		// If any gold remains, it is consumed as a partial pay attempt.
		if remainingGold > 0 {
			paid += remainingGold
			remainingGold = 0
		}
		firstUnpaid = i
		break
	}

	gs.Gold = remainingGold

	if firstUnpaid == len(payroll) {
		log.Printf("guild: upkeep day %d paid=%d (hired=%d, gold=%d)",
			day, paid, len(payroll), gs.Gold)
		return
	}

	unpaidCount := 0
	for _, p := range payroll[firstUnpaid:] {
		if err := FireAdventurer(db, p.ID); err != nil {
			log.Printf("guild: unpaid fire failed for %s (%s): %v", p.Name, p.ID, err)
			continue
		}
		unpaidCount++
		log.Printf("guild: %s (%s) quit after unpaid upkeep (due=%d)",
			p.Name, p.ID, p.Due)
	}

	short := totalDue - paid
	log.Printf("guild: upkeep day %d due=%d paid=%d short=%d unpaid_quit=%d gold=%d",
		day, totalDue, paid, short, unpaidCount, gs.Gold)
}

type hiredPayrollEntry struct {
	ID   string
	Name string
	Due  int64
}

func loadHiredPayroll(db *sql.DB) ([]hiredPayrollEntry, int64, error) {
	rows, err := db.Query(`
		SELECT id, name, level, guild_rank
		FROM adventurers
		WHERE hired = 1
		  AND current_hp > 0
		ORDER BY id
	`)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	var payroll []hiredPayrollEntry
	var total int64
	for rows.Next() {
		var p hiredPayrollEntry
		var level int64
		var rank string
		if err := rows.Scan(&p.ID, &p.Name, &level, &rank); err != nil {
			return nil, 0, err
		}
		p.Due = hiredUpkeepCost(level, rank)
		total += p.Due
		payroll = append(payroll, p)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}

	return payroll, total, nil
}

func hiredUpkeepCost(level int64, rank string) int64 {
	weight := guildRankWeight(rank)
	cost := int64(1) + (level*weight)/10
	if cost < 1 {
		return 1
	}
	return cost
}

func guildRankWeight(rank string) int64 {
	switch strings.ToLower(strings.TrimSpace(rank)) {
	case "wood":
		return 1
	case "iron":
		return 2
	case "copper":
		return 3
	case "silver":
		return 4
	case "gold":
		return 6
	case "platinum":
		return 8
	case "hero":
		return 12
	default:
		return 1
	}
}

// expireWanderers checks all wandering (unhired, available) adventurers and
// removes from the roster any whose wander_expires_at has passed.
func expireWanderers(db *sql.DB, now int64) {
	// Load only wandering+available adventurers — we don't touch on_mission ones here
	rows, err := db.Query(`
		SELECT id, name FROM adventurers
		WHERE hired = 0
		  AND wander_expires_at > 0
		  AND wander_expires_at <= ?
		  AND status = 'available'
		  AND current_hp > 0
	`, now)
	if err != nil {
		log.Printf("guild: expireWanderers query: %v", err)
		return
	}
	defer rows.Close()

	// Collect expired IDs — don't modify DB while iterating rows
	type expired struct{ id, name string }
	var toExpire []expired
	for rows.Next() {
		var e expired
		if err := rows.Scan(&e.id, &e.name); err != nil {
			log.Printf("guild: expireWanderers scan: %v", err)
			continue
		}
		toExpire = append(toExpire, e)
	}
	rows.Close() // close before writing

	for _, e := range toExpire {
		if err := expireWanderingAdventurer(db, e.id); err != nil {
			log.Printf("guild: expire %s: %v", e.id, err)
			continue
		}
		log.Printf("guild: %s (%s) wandered off", e.name, e.id)
	}
}

// trySpawnRonin picks a random adventurer from the pool and places them
// on the roster as a wandering ronin. Returns true if someone was spawned.
func trySpawnRonin(db *sql.DB, now int64) bool {
	// Double-check there's actually an open slot before spawning
	count, err := countRosteredAdventurers(db)
	if err != nil {
		log.Printf("guild: trySpawnRonin count: %v", err)
		return false
	}
	if count >= MAX_ROSTER_SIZE {
		return false // roster filled up between timer start and now
	}

	adv, err := pickRandomPoolAdventurer(db)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			log.Printf("guild: adventurer pool is empty, no one to spawn")
		} else {
			log.Printf("guild: pickRandomPoolAdventurer: %v", err)
		}
		return false
	}

	// Roll how long this ronin will stick around before wandering off
	wanderDuration := RollDice(WANDER_TIMER_EXPR)
	expiresAt := now + wanderDuration

	if err := spawnWanderingAdventurer(db, adv.ID, expiresAt); err != nil {
		log.Printf("guild: spawnWanderingAdventurer %s: %v", adv.ID, err)
		return false
	}

	log.Printf("guild: %s (%s) wandered in (staying ~%ds)", adv.Name, adv.ID, wanderDuration)
	return true
}

// OnMissionComplete is called by the tick loop in main.go after a mission
// resolves, for each adventurer who was on that mission.
// It handles the post-mission roster state for unhired adventurers:
//   - If hired: just set status back to available (tick loop already does this)
//   - If unhired and alive: reset their wander timer (they're back, but still ronin)
//   - If unhired and dead: wander_expires_at is already irrelevant (current_hp=0)
//
// The tick loop calls updateAdventurerAfterCombat first (HP/MP/status),
// then calls this function to handle the wander timer.
func OnMissionComplete(db *sql.DB, adv Adventurer) {
	// Dead adventurers need no roster management
	if adv.CurrentHP <= 0 {
		return
	}

	// Hired adventurers just go back to available — nothing to do here
	if adv.Hired {
		return
	}

	// Unhired adventurer returned alive — reset their wander timer
	// They get a fresh roll; they've had a drink and might leave any time
	now := time.Now().Unix()
	newExpiry := now + RollDice(WANDER_TIMER_EXPR)
	if err := resetWanderTimer(db, adv.ID, newExpiry); err != nil {
		log.Printf("guild: resetWanderTimer %s: %v", adv.ID, err)
		return
	}
	log.Printf("guild: %s (%s) returned from mission, wander timer reset", adv.Name, adv.ID)
}

// HireAdventurer is called by the POST /api/adventurers/:id/hire handler.
// Sets hired=1 and clears the wander timer — they're committed to the guild now.
func HireAdventurer(db *sql.DB, id string) error {
	adv, err := loadAdventurerByID(db, id)
	if err != nil {
		return err
	}

	// Can't hire a dead adventurer
	if adv.CurrentHP <= 0 {
		return errors.New("cannot hire a dead adventurer")
	}

	// Already hired — no-op
	if adv.Hired {
		return nil
	}

	return setAdventurerHired(db, id, true)
}

// FireAdventurer is called by the POST /api/adventurers/:id/fire handler.
// Clears hired=0. If the adventurer is currently idle, starts their wander timer
// immediately — they know they've been let go and will leave soon.
// If they're on a mission, OnMissionComplete will start the timer on return.
func FireAdventurer(db *sql.DB, id string) error {
	adv, err := loadAdventurerByID(db, id)
	if err != nil {
		return err
	}

	// Already not hired — no-op
	if !adv.Hired {
		return nil
	}

	// Clear the hired flag
	if err := setAdventurerHired(db, id, false); err != nil {
		return err
	}

	// If they're currently idle (not on a mission), start the wander timer now.
	// They just found out they're fired and will start making other plans.
	if adv.Status != StatusOnMission {
		now := time.Now().Unix()
		newExpiry := now + RollDice(WANDER_TIMER_EXPR)
		if err := resetWanderTimer(db, id, newExpiry); err != nil {
			return err
		}
		log.Printf("guild: %s (%s) fired, will wander off in ~%ds",
			adv.Name, id, newExpiry-now)
	} else {
		log.Printf("guild: %s (%s) fired mid-mission, will wander on return", adv.Name, id)
	}

	return nil
}

// FlushMPToHP converts current MP into HP at 1:1, capped at base HP.
// This can only be done while the adventurer is alive and not on a mission.
func FlushMPToHP(db *sql.DB, id string) error {
	adv, err := loadAdventurerByID(db, id)
	if err != nil {
		return err
	}
	if adv.CurrentHP <= 0 {
		return errors.New("cannot recover a dead adventurer")
	}
	if adv.Status == StatusOnMission {
		return errors.New("cannot recover while on mission")
	}

	missingHP := adv.BaseHP - adv.CurrentHP
	if missingHP <= 0 || adv.CurrentMP <= 0 {
		return nil
	}

	mpToSpend := minInt64(missingHP, adv.CurrentMP)
	return updateAdventurerAfterCombat(
		db,
		id,
		adv.CurrentHP+mpToSpend,
		adv.CurrentMP-mpToSpend,
		adv.Status,
	)
}

// FlushGoldToHP converts guild gold into HP at 1 gold : 10 HP, capped at base HP.
// This can only be done while the adventurer is alive and not on a mission.
func FlushGoldToHP(db *sql.DB, id string) error {
	adv, err := loadAdventurerByID(db, id)
	if err != nil {
		return err
	}
	if adv.CurrentHP <= 0 {
		return errors.New("cannot recover a dead adventurer")
	}
	if adv.Status == StatusOnMission {
		return errors.New("cannot recover while on mission")
	}

	missingHP := adv.BaseHP - adv.CurrentHP
	if missingHP <= 0 {
		return nil
	}

	gs, err := loadGuildState(db)
	if err != nil {
		return err
	}
	if gs.Gold < 1 {
		return nil
	}

	maxAffordableHP := gs.Gold * 10
	hpToRecover := minInt64(missingHP, maxAffordableHP)
	if hpToRecover <= 0 {
		return nil
	}

	// Spend whole gold; each 1 gold recovers up to 10 HP.
	goldToSpend := (hpToRecover + 9) / 10
	if goldToSpend > gs.Gold {
		goldToSpend = gs.Gold
	}
	actualRecover := minInt64(missingHP, goldToSpend*10)
	if actualRecover <= 0 {
		return nil
	}

	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if _, err := tx.Exec(
		`UPDATE adventurers SET current_hp = ? WHERE id = ?`,
		adv.CurrentHP+actualRecover, id,
	); err != nil {
		return err
	}

	if _, err := tx.Exec(
		`UPDATE guild_state SET gold = gold - ? WHERE id = 1`,
		goldToSpend,
	); err != nil {
		return err
	}

	return tx.Commit()
}

func minInt64(a, b int64) int64 {
	if a < b {
		return a
	}
	return b
}

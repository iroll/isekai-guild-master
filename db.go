// db.go — Database layer for Isekai Guild Master
// ------------------------------------------------
// This file owns everything SQLite-related:
//   - Opening/creating the database
//   - Schema definition and migrations
//   - All functions that read from or write to the DB
//
// DEPENDENCY: modernc.org/sqlite (pure-Go, no CGO required)
// Add it with:  go get modernc.org/sqlite
//
// ID CONVENTIONS (all entity IDs are strings):
//   Adventurers       → "A001", "A002", ...
//   Baddies           → "B001", "B002", ...
//   Mission templates → "M001", "M002", ...
//   Mission instances → auto-increment integer stored as int64

package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"

	_ "modernc.org/sqlite" // registers the "sqlite" driver
)

var ErrRankDowngrade = errors.New("guild rank cannot be reduced")

// ------------------------------------------------------------
// DB LIFECYCLE
// ------------------------------------------------------------

// openDB opens (or creates) the SQLite file, applies the schema,
// and runs any pending column migrations.
func openDB(path string) (*sql.DB, error) {
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, fmt.Errorf("open db: %w", err)
	}
	if err := db.Ping(); err != nil {
		return nil, fmt.Errorf("ping db: %w", err)
	}

	// WAL mode = better concurrent read performance
	if _, err := db.Exec(`PRAGMA journal_mode=WAL`); err != nil {
		return nil, fmt.Errorf("set WAL mode: %w", err)
	}

	if err := applySchema(db); err != nil {
		return nil, fmt.Errorf("apply schema: %w", err)
	}

	// Column migrations — errors intentionally ignored.
	// SQLite errors if the column already exists, which is fine;
	// we just want the column to be present.
	db.Exec(`ALTER TABLE adventurers ADD COLUMN party_role TEXT NOT NULL DEFAULT 'solo'`)
	db.Exec(`ALTER TABLE adventurers ADD COLUMN guild_rank TEXT NOT NULL DEFAULT 'wood'`)
	db.Exec(`ALTER TABLE adventurers ADD COLUMN current_hp INTEGER NOT NULL DEFAULT 0`)
	db.Exec(`ALTER TABLE adventurers ADD COLUMN current_mp INTEGER NOT NULL DEFAULT 0`)
	// Roster mechanic columns
	db.Exec(`ALTER TABLE adventurers ADD COLUMN hired INTEGER NOT NULL DEFAULT 0`)
	db.Exec(`ALTER TABLE adventurers ADD COLUMN wander_expires_at INTEGER NOT NULL DEFAULT 0`)
	db.Exec(`ALTER TABLE guild_state ADD COLUMN next_slot_fill_at INTEGER NOT NULL DEFAULT 0`)
	db.Exec(`ALTER TABLE baddies ADD COLUMN level INTEGER NOT NULL DEFAULT 1`)
	db.Exec(`ALTER TABLE baddies ADD COLUMN atk TEXT NOT NULL DEFAULT 'DEX'`)
	db.Exec(`ALTER TABLE mission_instances ADD COLUMN offer_slot_id INTEGER NOT NULL DEFAULT 0`)

	return db, nil
}

// applySchema creates all tables if they don't already exist.
// Safe to run on every startup — CREATE TABLE IF NOT EXISTS is idempotent.
func applySchema(db *sql.DB) error {
	schema := `
	-- Single-row global counters. id is always 1.
	CREATE TABLE IF NOT EXISTS guild_state (
		id                INTEGER PRIMARY KEY,
		gold              INTEGER NOT NULL DEFAULT 0,
		ticks             INTEGER NOT NULL DEFAULT 0,
		next_slot_fill_at INTEGER NOT NULL DEFAULT 0  -- Unix timestamp; 0 = no fill pending
	);
	INSERT OR IGNORE INTO guild_state (id, gold, ticks, next_slot_fill_at) VALUES (1, 0, 0, 0);

	-- Adventurers. PK is string ID from CSV (e.g. "A001").
	-- Static fields are re-seeded from CSV on every startup (never overwrites runtime fields).
	-- Runtime fields: guild_rank, party_role, current_hp, current_mp, status,
	--                 hired, wander_expires_at.
	CREATE TABLE IF NOT EXISTS adventurers (
		id         TEXT    PRIMARY KEY,
		name       TEXT    NOT NULL,
		level      INTEGER NOT NULL DEFAULT 1,
		xp         INTEGER NOT NULL DEFAULT 0,
		base_hp    INTEGER NOT NULL DEFAULT 0,  -- max HP (from CSV)
		base_mp    INTEGER NOT NULL DEFAULT 0,  -- max MP (from CSV)
		str        INTEGER NOT NULL DEFAULT 0,
		dex        INTEGER NOT NULL DEFAULT 0,
		con        INTEGER NOT NULL DEFAULT 0,
		int        INTEGER NOT NULL DEFAULT 0,
		wis        INTEGER NOT NULL DEFAULT 0,
		cha        INTEGER NOT NULL DEFAULT 0,
		isekai     INTEGER NOT NULL DEFAULT 0,  -- 0 or 1
		note       TEXT    NOT NULL DEFAULT '',
		guild_rank TEXT    NOT NULL DEFAULT 'wood',
		party_role TEXT    NOT NULL DEFAULT 'solo',
		current_hp INTEGER NOT NULL DEFAULT 0,  -- initialised to base_hp on first insert
		current_mp INTEGER NOT NULL DEFAULT 0,  -- initialised to base_mp on first insert
		status            TEXT    NOT NULL DEFAULT 'available', -- available / on_mission
		hired             INTEGER NOT NULL DEFAULT 0,          -- 0=ronin, 1=hired by guildmaster
		wander_expires_at INTEGER NOT NULL DEFAULT 0           -- Unix timestamp; 0 = not wandering
	);

	-- Baddies. Seeded from baddies.csv.
	-- level is an integer metadata field from the CSV.
	-- Stat columns are dice expressions (or fixed integers) rolled fresh at
	-- the start of each combat.
	CREATE TABLE IF NOT EXISTS baddies (
		id     TEXT PRIMARY KEY,
		name   TEXT NOT NULL,
		level  INTEGER NOT NULL DEFAULT 1,
		hp     TEXT NOT NULL,
		mp     TEXT NOT NULL,
		str    TEXT NOT NULL,
		dex    TEXT NOT NULL,
		con    TEXT NOT NULL,
		int    TEXT NOT NULL,
		wis    TEXT NOT NULL,
		cha    TEXT NOT NULL,
		atk    TEXT NOT NULL DEFAULT 'DEX', -- attack stat selector (STR/DEX/CON/INT/WIS/CHA)
		damage TEXT NOT NULL,  -- per-hit damage dice expression
		note   TEXT NOT NULL DEFAULT ''
	);

	-- Mission templates. Seeded from missions.csv.
	-- time_expr, gold_expr, baddie_count are dice expressions rolled at mission start.
	-- loot_tier is derived and persisted from mission difficulty scoring at startup.
	CREATE TABLE IF NOT EXISTS mission_templates (
		id           TEXT PRIMARY KEY,
		name         TEXT NOT NULL,
		description  TEXT NOT NULL,
		time_expr    TEXT NOT NULL,   -- dice expr → duration in seconds
		baddie_id    TEXT NOT NULL,   -- FK → baddies.id
		baddie_count TEXT NOT NULL,   -- dice expr → number of enemies
		gold_expr    TEXT NOT NULL,   -- dice expr → gold reward
		loot_tier    TEXT NOT NULL DEFAULT ''
	);

	-- Mission instances. One row per started mission.
	-- adventurer_ids: JSON array of strings e.g. '["A001","A002"]'
	-- combat_log:     JSON array of strings, one entry per combat event
	-- result:         "pending" | "victory" | "defeat"
	-- offer_slot_id:  board slot this mission came from (0 = legacy/unknown)
	CREATE TABLE IF NOT EXISTS mission_instances (
		id             INTEGER PRIMARY KEY AUTOINCREMENT,
		template_id    TEXT    NOT NULL,
		started_at     INTEGER NOT NULL,
		ends_at        INTEGER NOT NULL,
		completed      INTEGER NOT NULL DEFAULT 0,
		offer_slot_id  INTEGER NOT NULL DEFAULT 0,
		adventurer_ids TEXT    NOT NULL DEFAULT '[]',
		gold_reward    INTEGER NOT NULL DEFAULT 0,
		result         TEXT    NOT NULL DEFAULT 'pending',
		combat_log     TEXT    NOT NULL DEFAULT '[]'
	);

	-- Mission board slots.
	-- template_id = '' means the slot is currently empty and refilling.
	CREATE TABLE IF NOT EXISTS mission_board_slots (
		slot_id     INTEGER PRIMARY KEY,
		template_id TEXT    NOT NULL DEFAULT '',
		locked      INTEGER NOT NULL DEFAULT 0,
		refill_at   INTEGER NOT NULL DEFAULT 0
	);
	`
	_, err := db.Exec(schema)
	return err
}

// ------------------------------------------------------------
// GUILD STATE
// ------------------------------------------------------------

type GuildState struct {
	Gold           int64
	Ticks          int64
	NextSlotFillAt int64 // Unix timestamp for next roster slot fill; 0 = no fill pending
}

func loadGuildState(db *sql.DB) (GuildState, error) {
	var gs GuildState
	err := db.QueryRow(`SELECT gold, ticks, next_slot_fill_at FROM guild_state WHERE id = 1`).
		Scan(&gs.Gold, &gs.Ticks, &gs.NextSlotFillAt)
	if err != nil {
		return GuildState{}, fmt.Errorf("loadGuildState: %w", err)
	}
	return gs, nil
}

func saveGuildState(db *sql.DB, gs GuildState) error {
	_, err := db.Exec(
		`UPDATE guild_state SET gold = ?, ticks = ?, next_slot_fill_at = ? WHERE id = 1`,
		gs.Gold, gs.Ticks, gs.NextSlotFillAt,
	)
	return err
}

// ------------------------------------------------------------
// ADVENTURERS
// ------------------------------------------------------------

// upsertAdventurer inserts a new adventurer or refreshes static seed fields.
// Runtime fields (guild_rank, party_role, current_hp/mp, status,
// hired, wander_expires_at) are NEVER overwritten here — they belong
// to the game, not the CSV.
func upsertAdventurer(db *sql.DB, a Adventurer) error {
	_, err := db.Exec(`
		INSERT INTO adventurers
			(id, name, level, xp, base_hp, base_mp,
			 str, dex, con, int, wis, cha, isekai, note,
			 current_hp, current_mp)
		VALUES
			(?, ?, ?, ?, ?, ?,
			 ?, ?, ?, ?, ?, ?, ?, ?,
			 ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			name    = excluded.name,
			level   = excluded.level,
			xp      = excluded.xp,
			base_hp = excluded.base_hp,
			base_mp = excluded.base_mp,
			str     = excluded.str,
			dex     = excluded.dex,
			con     = excluded.con,
			int     = excluded.int,
			wis     = excluded.wis,
			cha     = excluded.cha,
			isekai  = excluded.isekai,
			note    = excluded.note
			-- current_hp, current_mp, guild_rank, party_role, status,
			-- hired, wander_expires_at NOT touched
	`,
		a.ID, a.Name, a.Level, a.XP, a.BaseHP, a.BaseMP,
		a.STR, a.DEX, a.CON, a.INT, a.WIS, a.CHA, a.Isekai, a.Note,
		a.BaseHP, a.BaseMP, // seed current values on first insert only
	)
	if err != nil {
		return fmt.Errorf("upsertAdventurer id=%s: %w", a.ID, err)
	}
	return nil
}

func loadAllAdventurers(db *sql.DB) ([]Adventurer, error) {
	rows, err := db.Query(`
		SELECT id, name, level, xp, base_hp, base_mp,
		       str, dex, con, int, wis, cha,
		       isekai, note, guild_rank, party_role,
		       current_hp, current_mp, status,
		       hired, wander_expires_at
		FROM adventurers ORDER BY id
	`)
	if err != nil {
		return nil, fmt.Errorf("loadAllAdventurers: %w", err)
	}
	defer rows.Close()

	var out []Adventurer
	for rows.Next() {
		var a Adventurer
		if err := rows.Scan(
			&a.ID, &a.Name, &a.Level, &a.XP, &a.BaseHP, &a.BaseMP,
			&a.STR, &a.DEX, &a.CON, &a.INT, &a.WIS, &a.CHA,
			&a.Isekai, &a.Note, &a.GuildRank, &a.PartyRole,
			&a.CurrentHP, &a.CurrentMP, &a.Status,
			&a.Hired, &a.WanderExpiresAt,
		); err != nil {
			return nil, fmt.Errorf("loadAllAdventurers scan: %w", err)
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func loadAdventurerByID(db *sql.DB, id string) (Adventurer, error) {
	var a Adventurer
	err := db.QueryRow(`
		SELECT id, name, level, xp, base_hp, base_mp,
		       str, dex, con, int, wis, cha,
		       isekai, note, guild_rank, party_role,
		       current_hp, current_mp, status,
		       hired, wander_expires_at
		FROM adventurers WHERE id = ?
	`, id).Scan(
		&a.ID, &a.Name, &a.Level, &a.XP, &a.BaseHP, &a.BaseMP,
		&a.STR, &a.DEX, &a.CON, &a.INT, &a.WIS, &a.CHA,
		&a.Isekai, &a.Note, &a.GuildRank, &a.PartyRole,
		&a.CurrentHP, &a.CurrentMP, &a.Status,
		&a.Hired, &a.WanderExpiresAt,
	)
	if err != nil {
		return Adventurer{}, fmt.Errorf("loadAdventurerByID id=%s: %w", id, err)
	}
	return a, nil
}

func loadAdventurerByIDTx(tx *sql.Tx, id string) (Adventurer, error) {
	var a Adventurer
	err := tx.QueryRow(`
		SELECT id, name, level, xp, base_hp, base_mp,
		       str, dex, con, int, wis, cha,
		       isekai, note, guild_rank, party_role,
		       current_hp, current_mp, status,
		       hired, wander_expires_at
		FROM adventurers WHERE id = ?
	`, id).Scan(
		&a.ID, &a.Name, &a.Level, &a.XP, &a.BaseHP, &a.BaseMP,
		&a.STR, &a.DEX, &a.CON, &a.INT, &a.WIS, &a.CHA,
		&a.Isekai, &a.Note, &a.GuildRank, &a.PartyRole,
		&a.CurrentHP, &a.CurrentMP, &a.Status,
		&a.Hired, &a.WanderExpiresAt,
	)
	if err != nil {
		return Adventurer{}, fmt.Errorf("loadAdventurerByIDTx id=%s: %w", id, err)
	}
	return a, nil
}

func setAdventurerStatus(db *sql.DB, id string, status string) error {
	_, err := db.Exec(`UPDATE adventurers SET status = ? WHERE id = ?`, status, id)
	if err != nil {
		return fmt.Errorf("setAdventurerStatus id=%s: %w", id, err)
	}
	return nil
}

func setAdventurerStatusTx(tx *sql.Tx, id string, status string) error {
	result, err := tx.Exec(`UPDATE adventurers SET status = ? WHERE id = ?`, status, id)
	if err != nil {
		return fmt.Errorf("setAdventurerStatusTx id=%s: %w", id, err)
	}
	rows, err := result.RowsAffected()
	if err == nil && rows == 0 {
		return fmt.Errorf("setAdventurerStatusTx id=%s: no rows updated", id)
	}
	return nil
}

func updateAdventurerRankAndRole(db *sql.DB, id string, guildRank, partyRole string) error {
	current, err := loadAdventurerByID(db, id)
	if err != nil {
		return err
	}

	newRank := strings.ToLower(strings.TrimSpace(guildRank))
	if guildRankValue(newRank) < guildRankValue(current.GuildRank) {
		return fmt.Errorf("%w: %s -> %s", ErrRankDowngrade, current.GuildRank, newRank)
	}

	_, err = db.Exec(
		`UPDATE adventurers SET guild_rank = ?, party_role = ? WHERE id = ?`,
		newRank, partyRole, id,
	)
	if err != nil {
		return fmt.Errorf("updateAdventurerRankAndRole id=%s: %w", id, err)
	}
	return nil
}

func guildRankValue(rank string) int {
	switch strings.ToLower(strings.TrimSpace(rank)) {
	case "wood":
		return 0
	case "iron":
		return 1
	case "copper":
		return 2
	case "silver":
		return 3
	case "gold":
		return 4
	case "platinum":
		return 5
	case "hero":
		return 6
	default:
		return -1
	}
}

// updateAdventurerAfterCombat writes back HP, MP, and status after a mission.
// If an adventurer died, status will be "dead" and HP will be 0.
func updateAdventurerAfterCombat(db *sql.DB, id string, currentHP, currentMP int64, status string) error {
	_, err := db.Exec(
		`UPDATE adventurers SET current_hp = ?, current_mp = ?, status = ? WHERE id = ?`,
		currentHP, currentMP, status, id,
	)
	if err != nil {
		return fmt.Errorf("updateAdventurerAfterCombat id=%s: %w", id, err)
	}
	return nil
}

// updateAdventurerProgressAfterMission writes full post-mission progression:
// level, xp, core stats, max HP/MP, current HP/MP, and status.
func updateAdventurerProgressAfterMission(db *sql.DB, adv Adventurer, status string) error {
	_, err := db.Exec(
		`UPDATE adventurers
		 SET level = ?, xp = ?,
		     base_hp = ?, base_mp = ?,
		     str = ?, dex = ?, con = ?, int = ?, wis = ?, cha = ?,
		     current_hp = ?, current_mp = ?, status = ?
		 WHERE id = ?`,
		adv.Level, adv.XP,
		adv.BaseHP, adv.BaseMP,
		adv.STR, adv.DEX, adv.CON, adv.INT, adv.WIS, adv.CHA,
		adv.CurrentHP, adv.CurrentMP, status,
		adv.ID,
	)
	if err != nil {
		return fmt.Errorf("updateAdventurerProgressAfterMission id=%s: %w", adv.ID, err)
	}
	return nil
}

// ------------------------------------------------------------
// BADDIES
// ------------------------------------------------------------

// upsertBaddie fully replaces baddie rows on conflict — baddies have no
// runtime state so a full replace is always safe.
func upsertBaddie(db *sql.DB, b Baddie) error {
	_, err := db.Exec(`
		INSERT INTO baddies (id, name, level, hp, mp, str, dex, con, int, wis, cha, atk, damage, note)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			name = excluded.name, level = excluded.level, hp = excluded.hp, mp = excluded.mp,
			str = excluded.str, dex = excluded.dex, con = excluded.con,
			int = excluded.int, wis = excluded.wis, cha = excluded.cha, atk = excluded.atk,
			damage = excluded.damage, note = excluded.note
	`,
		b.ID, b.Name, b.Level, b.HP, b.MP, b.STR, b.DEX, b.CON,
		b.INT, b.WIS, b.CHA, b.Atk, b.Damage, b.Note,
	)
	if err != nil {
		return fmt.Errorf("upsertBaddie id=%s: %w", b.ID, err)
	}
	return nil
}

func loadBaddieByID(db *sql.DB, id string) (Baddie, error) {
	var b Baddie
	err := db.QueryRow(`
		SELECT id, name, level, hp, mp, str, dex, con, int, wis, cha, atk, damage, note
		FROM baddies WHERE id = ?
	`, id).Scan(
		&b.ID, &b.Name, &b.Level, &b.HP, &b.MP, &b.STR, &b.DEX, &b.CON,
		&b.INT, &b.WIS, &b.CHA, &b.Atk, &b.Damage, &b.Note,
	)
	if err != nil {
		return Baddie{}, fmt.Errorf("loadBaddieByID id=%s: %w", id, err)
	}
	return b, nil
}

func loadAllBaddies(db *sql.DB) ([]Baddie, error) {
	rows, err := db.Query(`
		SELECT id, name, level, hp, mp, str, dex, con, int, wis, cha, atk, damage, note
		FROM baddies ORDER BY id
	`)
	if err != nil {
		return nil, fmt.Errorf("loadAllBaddies: %w", err)
	}
	defer rows.Close()

	var out []Baddie
	for rows.Next() {
		var b Baddie
		if err := rows.Scan(
			&b.ID, &b.Name, &b.Level, &b.HP, &b.MP, &b.STR, &b.DEX, &b.CON,
			&b.INT, &b.WIS, &b.CHA, &b.Atk, &b.Damage, &b.Note,
		); err != nil {
			return nil, fmt.Errorf("loadAllBaddies scan: %w", err)
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// ------------------------------------------------------------
// MISSION TEMPLATES
// ------------------------------------------------------------

func upsertMissionTemplate(db *sql.DB, t MissionTemplate) error {
	_, err := db.Exec(`
		INSERT INTO mission_templates
			(id, name, description, time_expr, baddie_id, baddie_count, gold_expr, loot_tier)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			name         = excluded.name,
			description  = excluded.description,
			time_expr    = excluded.time_expr,
			baddie_id    = excluded.baddie_id,
			baddie_count = excluded.baddie_count,
			gold_expr    = excluded.gold_expr,
			loot_tier    = excluded.loot_tier
	`,
		t.ID, t.Name, t.Description, t.TimeExpr,
		t.BaddieID, t.BaddieCount, t.GoldExpr, t.LootTier,
	)
	if err != nil {
		return fmt.Errorf("upsertMissionTemplate id=%s: %w", t.ID, err)
	}
	return nil
}

func loadAllMissionTemplates(db *sql.DB) ([]MissionTemplate, error) {
	rows, err := db.Query(`
		SELECT id, name, description, time_expr, baddie_id, baddie_count, gold_expr, loot_tier
		FROM mission_templates ORDER BY id
	`)
	if err != nil {
		return nil, fmt.Errorf("loadAllMissionTemplates: %w", err)
	}
	defer rows.Close()

	var out []MissionTemplate
	for rows.Next() {
		var t MissionTemplate
		if err := rows.Scan(
			&t.ID, &t.Name, &t.Description, &t.TimeExpr,
			&t.BaddieID, &t.BaddieCount, &t.GoldExpr, &t.LootTier,
		); err != nil {
			return nil, fmt.Errorf("loadAllMissionTemplates scan: %w", err)
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func loadMissionTemplateByID(db *sql.DB, id string) (MissionTemplate, error) {
	var t MissionTemplate
	err := db.QueryRow(`
		SELECT id, name, description, time_expr, baddie_id, baddie_count, gold_expr, loot_tier
		FROM mission_templates WHERE id = ?
	`, id).Scan(
		&t.ID, &t.Name, &t.Description, &t.TimeExpr,
		&t.BaddieID, &t.BaddieCount, &t.GoldExpr, &t.LootTier,
	)
	if err != nil {
		return MissionTemplate{}, fmt.Errorf("loadMissionTemplateByID id=%s: %w", id, err)
	}
	return t, nil
}

func loadMissionTemplateByIDTx(tx *sql.Tx, id string) (MissionTemplate, error) {
	var t MissionTemplate
	err := tx.QueryRow(`
		SELECT id, name, description, time_expr, baddie_id, baddie_count, gold_expr, loot_tier
		FROM mission_templates WHERE id = ?
	`, id).Scan(
		&t.ID, &t.Name, &t.Description, &t.TimeExpr,
		&t.BaddieID, &t.BaddieCount, &t.GoldExpr, &t.LootTier,
	)
	if err != nil {
		return MissionTemplate{}, fmt.Errorf("loadMissionTemplateByIDTx id=%s: %w", id, err)
	}
	return t, nil
}

func updateMissionTemplateLootTier(db *sql.DB, id string, lootTier string) error {
	_, err := db.Exec(
		`UPDATE mission_templates SET loot_tier = ? WHERE id = ?`,
		lootTier, id,
	)
	if err != nil {
		return fmt.Errorf("updateMissionTemplateLootTier id=%s: %w", id, err)
	}
	return nil
}

// ------------------------------------------------------------
// MISSION INSTANCES
// ------------------------------------------------------------

func loadAllMissionInstances(db *sql.DB) ([]MissionInstance, error) {
	rows, err := db.Query(`
		SELECT id, template_id, started_at, ends_at, completed, offer_slot_id,
		       adventurer_ids, gold_reward, result, combat_log
		FROM mission_instances ORDER BY id
	`)
	if err != nil {
		return nil, fmt.Errorf("loadAllMissionInstances: %w", err)
	}
	defer rows.Close()

	var out []MissionInstance
	for rows.Next() {
		var m MissionInstance
		var completedInt int
		var idsJSON, logJSON string

		if err := rows.Scan(
			&m.ID, &m.TemplateID, &m.StartedAt, &m.EndsAt,
			&completedInt, &m.OfferSlotID, &idsJSON, &m.GoldReward, &m.Result, &logJSON,
		); err != nil {
			return nil, fmt.Errorf("loadAllMissionInstances scan: %w", err)
		}

		m.Completed = completedInt == 1

		if err := json.Unmarshal([]byte(idsJSON), &m.AdventurerIDs); err != nil {
			log.Printf("warning: mission %d bad adventurer_ids: %v", m.ID, err)
			m.AdventurerIDs = []string{}
		}
		if err := json.Unmarshal([]byte(logJSON), &m.CombatLog); err != nil {
			m.CombatLog = []string{}
		}

		out = append(out, m)
	}
	return out, rows.Err()
}

func insertMissionInstance(db *sql.DB, m *MissionInstance) error {
	idsJSON, err := json.Marshal(m.AdventurerIDs)
	if err != nil {
		return fmt.Errorf("insertMissionInstance marshal ids: %w", err)
	}

	result, err := db.Exec(`
		INSERT INTO mission_instances
			(template_id, started_at, ends_at, completed, offer_slot_id, adventurer_ids, gold_reward, result, combat_log)
		VALUES (?, ?, ?, 0, ?, ?, ?, 'pending', '[]')
	`, m.TemplateID, m.StartedAt, m.EndsAt, m.OfferSlotID, string(idsJSON), m.GoldReward)
	if err != nil {
		return fmt.Errorf("insertMissionInstance: %w", err)
	}

	m.ID, err = result.LastInsertId()
	if err != nil {
		return fmt.Errorf("insertMissionInstance lastInsertId: %w", err)
	}
	return nil
}

func insertMissionInstanceTx(tx *sql.Tx, m *MissionInstance) error {
	idsJSON, err := json.Marshal(m.AdventurerIDs)
	if err != nil {
		return fmt.Errorf("insertMissionInstanceTx marshal ids: %w", err)
	}

	result, err := tx.Exec(`
		INSERT INTO mission_instances
			(template_id, started_at, ends_at, completed, offer_slot_id, adventurer_ids, gold_reward, result, combat_log)
		VALUES (?, ?, ?, 0, ?, ?, ?, 'pending', '[]')
	`, m.TemplateID, m.StartedAt, m.EndsAt, m.OfferSlotID, string(idsJSON), m.GoldReward)
	if err != nil {
		return fmt.Errorf("insertMissionInstanceTx: %w", err)
	}

	m.ID, err = result.LastInsertId()
	if err != nil {
		return fmt.Errorf("insertMissionInstanceTx lastInsertId: %w", err)
	}
	return nil
}

// completeMissionInstance marks a mission done and stores the combat outcome and log.
func completeMissionInstance(db *sql.DB, missionID int64, result string, combatLog []string) error {
	logJSON, err := json.Marshal(combatLog)
	if err != nil {
		return fmt.Errorf("completeMissionInstance marshal log: %w", err)
	}
	_, err = db.Exec(`
		UPDATE mission_instances SET completed = 1, result = ?, combat_log = ?
		WHERE id = ?
	`, result, string(logJSON), missionID)
	if err != nil {
		return fmt.Errorf("completeMissionInstance id=%d: %w", missionID, err)
	}
	return nil
}

// ------------------------------------------------------------
// MISSION BOARD SLOTS
// ------------------------------------------------------------

func ensureMissionBoardSlots(db *sql.DB, slotCount int64) error {
	for slotID := int64(1); slotID <= slotCount; slotID++ {
		if _, err := db.Exec(`
			INSERT OR IGNORE INTO mission_board_slots (slot_id, template_id, locked, refill_at)
			VALUES (?, '', 0, 0)
		`, slotID); err != nil {
			return fmt.Errorf("ensureMissionBoardSlots slot=%d: %w", slotID, err)
		}
	}
	return nil
}

func loadMissionBoardSlots(db *sql.DB) ([]MissionBoardSlot, error) {
	rows, err := db.Query(`
		SELECT slot_id, template_id, locked, refill_at
		FROM mission_board_slots
		ORDER BY slot_id
	`)
	if err != nil {
		return nil, fmt.Errorf("loadMissionBoardSlots: %w", err)
	}
	defer rows.Close()

	var out []MissionBoardSlot
	for rows.Next() {
		var slot MissionBoardSlot
		var lockedInt int
		if err := rows.Scan(&slot.SlotID, &slot.TemplateID, &lockedInt, &slot.RefillAt); err != nil {
			return nil, fmt.Errorf("loadMissionBoardSlots scan: %w", err)
		}
		slot.Locked = lockedInt == 1
		out = append(out, slot)
	}
	return out, rows.Err()
}

func loadMissionBoardSlotByID(db *sql.DB, slotID int64) (MissionBoardSlot, error) {
	var slot MissionBoardSlot
	var lockedInt int
	err := db.QueryRow(`
		SELECT slot_id, template_id, locked, refill_at
		FROM mission_board_slots
		WHERE slot_id = ?
	`, slotID).Scan(&slot.SlotID, &slot.TemplateID, &lockedInt, &slot.RefillAt)
	if err != nil {
		return MissionBoardSlot{}, fmt.Errorf("loadMissionBoardSlotByID slot=%d: %w", slotID, err)
	}
	slot.Locked = lockedInt == 1
	return slot, nil
}

func loadMissionBoardSlotByIDTx(tx *sql.Tx, slotID int64) (MissionBoardSlot, error) {
	var slot MissionBoardSlot
	var lockedInt int
	err := tx.QueryRow(`
		SELECT slot_id, template_id, locked, refill_at
		FROM mission_board_slots
		WHERE slot_id = ?
	`, slotID).Scan(&slot.SlotID, &slot.TemplateID, &lockedInt, &slot.RefillAt)
	if err != nil {
		return MissionBoardSlot{}, fmt.Errorf("loadMissionBoardSlotByIDTx slot=%d: %w", slotID, err)
	}
	slot.Locked = lockedInt == 1
	return slot, nil
}

func saveMissionBoardSlot(db *sql.DB, slot MissionBoardSlot) error {
	lockedInt := 0
	if slot.Locked {
		lockedInt = 1
	}
	_, err := db.Exec(`
		UPDATE mission_board_slots
		SET template_id = ?, locked = ?, refill_at = ?
		WHERE slot_id = ?
	`, slot.TemplateID, lockedInt, slot.RefillAt, slot.SlotID)
	if err != nil {
		return fmt.Errorf("saveMissionBoardSlot slot=%d: %w", slot.SlotID, err)
	}
	return nil
}

func setMissionBoardSlotLocked(db *sql.DB, slotID int64, locked bool) error {
	lockedInt := 0
	if locked {
		lockedInt = 1
	}
	_, err := db.Exec(`UPDATE mission_board_slots SET locked = ? WHERE slot_id = ?`, lockedInt, slotID)
	if err != nil {
		return fmt.Errorf("setMissionBoardSlotLocked slot=%d: %w", slotID, err)
	}
	return nil
}

func setMissionBoardSlotLockedTx(tx *sql.Tx, slotID int64, locked bool) error {
	lockedInt := 0
	if locked {
		lockedInt = 1
	}
	result, err := tx.Exec(`UPDATE mission_board_slots SET locked = ? WHERE slot_id = ?`, lockedInt, slotID)
	if err != nil {
		return fmt.Errorf("setMissionBoardSlotLockedTx slot=%d: %w", slotID, err)
	}
	rows, err := result.RowsAffected()
	if err == nil && rows == 0 {
		return fmt.Errorf("setMissionBoardSlotLockedTx slot=%d: no rows updated", slotID)
	}
	return nil
}

func clearMissionBoardSlotForRefill(db *sql.DB, slotID int64, refillAt int64) error {
	_, err := db.Exec(`
		UPDATE mission_board_slots
		SET template_id = '', locked = 0, refill_at = ?
		WHERE slot_id = ?
	`, refillAt, slotID)
	if err != nil {
		return fmt.Errorf("clearMissionBoardSlotForRefill slot=%d: %w", slotID, err)
	}
	return nil
}

func setMissionBoardSlotTemplate(db *sql.DB, slotID int64, templateID string) error {
	_, err := db.Exec(`
		UPDATE mission_board_slots
		SET template_id = ?, locked = 0, refill_at = 0
		WHERE slot_id = ?
	`, templateID, slotID)
	if err != nil {
		return fmt.Errorf("setMissionBoardSlotTemplate slot=%d: %w", slotID, err)
	}
	return nil
}

func pickRandomMissionTemplateID(db *sql.DB) (string, error) {
	var id string
	err := db.QueryRow(`SELECT id FROM mission_templates ORDER BY RANDOM() LIMIT 1`).Scan(&id)
	if err != nil {
		return "", fmt.Errorf("pickRandomMissionTemplateID: %w", err)
	}
	return id, nil
}

// ------------------------------------------------------------
// ROSTER MANAGEMENT (called by guild.go)
// ------------------------------------------------------------

// loadRosteredAdventurers returns all adventurers currently on the roster —
// meaning alive (current_hp > 0) and either hired or wandering (wander_expires_at > 0).
// Dead adventurers and pool adventurers (not yet spawned) are excluded.
func loadRosteredAdventurers(db *sql.DB) ([]Adventurer, error) {
	rows, err := db.Query(`
		SELECT id, name, level, xp, base_hp, base_mp,
		       str, dex, con, int, wis, cha,
		       isekai, note, guild_rank, party_role,
		       current_hp, current_mp, status,
		       hired, wander_expires_at
		FROM adventurers
		WHERE current_hp > 0
		  AND (hired = 1 OR wander_expires_at > 0)
		ORDER BY id
	`)
	if err != nil {
		return nil, fmt.Errorf("loadRosteredAdventurers: %w", err)
	}
	defer rows.Close()

	var out []Adventurer
	for rows.Next() {
		var a Adventurer
		if err := rows.Scan(
			&a.ID, &a.Name, &a.Level, &a.XP, &a.BaseHP, &a.BaseMP,
			&a.STR, &a.DEX, &a.CON, &a.INT, &a.WIS, &a.CHA,
			&a.Isekai, &a.Note, &a.GuildRank, &a.PartyRole,
			&a.CurrentHP, &a.CurrentMP, &a.Status,
			&a.Hired, &a.WanderExpiresAt,
		); err != nil {
			return nil, fmt.Errorf("loadRosteredAdventurers scan: %w", err)
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// countRosteredAdventurers returns the number of adventurers currently on the
// roster (hired OR wandering). Used to check against MAX_ROSTER_SIZE.
func countRosteredAdventurers(db *sql.DB) (int, error) {
	var count int
	err := db.QueryRow(`
		SELECT COUNT(*) FROM adventurers
		WHERE current_hp > 0
		  AND (hired = 1 OR wander_expires_at > 0)
	`).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("countRosteredAdventurers: %w", err)
	}
	return count, nil
}

// pickRandomPoolAdventurer selects a random adventurer from the pool:
// alive (current_hp > 0), not hired, not currently wandering (wander_expires_at = 0),
// and not on a mission. Returns sql.ErrNoRows if the pool is empty.
func pickRandomPoolAdventurer(db *sql.DB) (Adventurer, error) {
	var a Adventurer
	err := db.QueryRow(`
		SELECT id, name, level, xp, base_hp, base_mp,
		       str, dex, con, int, wis, cha,
		       isekai, note, guild_rank, party_role,
		       current_hp, current_mp, status,
		       hired, wander_expires_at
		FROM adventurers
		WHERE current_hp > 0
		  AND hired = 0
		  AND wander_expires_at = 0
		  AND status != 'on_mission'
		ORDER BY RANDOM()
		LIMIT 1
	`).Scan(
		&a.ID, &a.Name, &a.Level, &a.XP, &a.BaseHP, &a.BaseMP,
		&a.STR, &a.DEX, &a.CON, &a.INT, &a.WIS, &a.CHA,
		&a.Isekai, &a.Note, &a.GuildRank, &a.PartyRole,
		&a.CurrentHP, &a.CurrentMP, &a.Status,
		&a.Hired, &a.WanderExpiresAt,
	)
	if err != nil {
		return Adventurer{}, fmt.Errorf("pickRandomPoolAdventurer: %w", err)
	}
	return a, nil
}

// spawnWanderingAdventurer sets wander_expires_at on an adventurer,
// bringing them onto the roster as a ronin. Called when a slot fill timer fires.
func spawnWanderingAdventurer(db *sql.DB, id string, expiresAt int64) error {
	_, err := db.Exec(
		`UPDATE adventurers SET wander_expires_at = ? WHERE id = ?`,
		expiresAt, id,
	)
	if err != nil {
		return fmt.Errorf("spawnWanderingAdventurer id=%s: %w", id, err)
	}
	return nil
}

// expireWanderingAdventurer removes an adventurer from the roster by clearing
// their wander timer. Called when their timer runs out and they leave.
func expireWanderingAdventurer(db *sql.DB, id string) error {
	_, err := db.Exec(
		`UPDATE adventurers SET wander_expires_at = 0 WHERE id = ?`,
		id,
	)
	if err != nil {
		return fmt.Errorf("expireWanderingAdventurer id=%s: %w", id, err)
	}
	return nil
}

// setAdventurerHired sets or clears the hired flag for an adventurer.
// When hiring: also clears wander_expires_at (they're no longer a ronin on a clock).
// When firing: wander_expires_at stays 0; guild.go will set a new one on return.
func setAdventurerHired(db *sql.DB, id string, hired bool) error {
	hiredInt := 0
	if hired {
		hiredInt = 1
	}

	var err error
	if hired {
		// Hiring: clear the wander timer — they're committed now
		_, err = db.Exec(
			`UPDATE adventurers SET hired = ?, wander_expires_at = 0 WHERE id = ?`,
			hiredInt, id,
		)
	} else {
		// Firing: just clear the hired flag.
		// wander_expires_at will be set by guild.go when they return from
		// any current mission, or immediately if they're idle.
		_, err = db.Exec(
			`UPDATE adventurers SET hired = ? WHERE id = ?`,
			hiredInt, id,
		)
	}
	if err != nil {
		return fmt.Errorf("setAdventurerHired id=%s hired=%v: %w", id, hired, err)
	}
	return nil
}

// resetWanderTimer sets a fresh wander_expires_at on an unhired adventurer.
// Called when an unhired adventurer returns from a mission.
func resetWanderTimer(db *sql.DB, id string, expiresAt int64) error {
	_, err := db.Exec(
		`UPDATE adventurers SET wander_expires_at = ? WHERE id = ?`,
		expiresAt, id,
	)
	if err != nil {
		return fmt.Errorf("resetWanderTimer id=%s: %w", id, err)
	}
	return nil
}

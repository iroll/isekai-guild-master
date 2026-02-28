// main.go — Isekai Guild Master
// -----------------------------------------------
// Changes in this revision:
//   - Roster management: hired boolean, wander timers, slot filling
//   - guild.go wired into tick loop via TickGuild() and OnMissionComplete()
//   - handleGetAdventurers now serves only rostered adventurers
//   - hire/fire HTTP endpoints added
//   - All entity IDs are now strings ("A001", "B001", "M001")
//   - Mission templates moved from hardcoded map → missions.csv → DB
//   - Baddies seeded from baddies.csv → DB
//   - Adventurer IDs updated to "A00x" format
//   - Adventurer struct gains BaseHP/BaseMP/CurrentHP/CurrentMP
//   - MissionInstance gains GoldReward, Result, CombatLog
//   - Tick loop wired to new mission_instances table
//   - Templates handler now reads from DB
//
// PROJECT LAYOUT:
//   main.go
//   db.go
//   combat.go         ← coming next
//   adventurers.csv
//   baddies.csv
//   missions.csv
//   client/
//     index.html
//     adventurer.html
//     style.css
//
// SETUP:
//   go mod init guild
//   go get modernc.org/sqlite
//   go run .

package main

import (
	"context"
	"database/sql"
	"encoding/csv"
	"errors"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// ------------------------------------------------------------
// DOMAIN TYPES
// ------------------------------------------------------------

// Adventurer represents a guild member.
// IDs are strings like "A001".
// BaseHP/BaseMP are the CSV values (max stats).
// CurrentHP/CurrentMP are runtime values that change during combat.
type Adventurer struct {
	ID   string `json:"id"`
	Name string `json:"name"`

	Level int64 `json:"level"`
	XP    int64 `json:"xp"`

	BaseHP int64 `json:"base_hp"` // max HP from CSV
	BaseMP int64 `json:"base_mp"` // max MP from CSV

	STR int64 `json:"str"`
	DEX int64 `json:"dex"`
	CON int64 `json:"con"`
	INT int64 `json:"int"`
	WIS int64 `json:"wis"`
	CHA int64 `json:"cha"`

	Isekai int64  `json:"isekai"`
	Note   string `json:"note"`

	// Runtime-mutable — never overwritten by CSV seeder
	GuildRank       string `json:"guild_rank"` // wood/iron/copper/silver/gold/platinum/hero
	PartyRole       string `json:"party_role"` // solo/tank/fighter/ranger/caster/healer
	CurrentHP       int64  `json:"current_hp"`
	CurrentMP       int64  `json:"current_mp"`
	Status          string `json:"status"`            // available / on_mission
	Hired           bool   `json:"hired"`             // true = contracted by guildmaster
	WanderExpiresAt int64  `json:"wander_expires_at"` // Unix timestamp; 0 = not wandering
}

// Baddie is an enemy type loaded from baddies.csv.
// Level is integer metadata from the CSV.
// HP/MP and combat stat fields are dice expressions (or fixed integers as text)
// rolled fresh at the start of each combat.
type Baddie struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Level  int64  `json:"level"`
	HP     string `json:"hp"`
	MP     string `json:"mp"`
	STR    string `json:"str"`
	DEX    string `json:"dex"`
	CON    string `json:"con"`
	INT    string `json:"int"`
	WIS    string `json:"wis"`
	CHA    string `json:"cha"`
	Atk    string `json:"atk"`
	Damage string `json:"damage"`
	Note   string `json:"note"`
}

// Adventurer status constants
const (
	StatusAvailable = "available"
	StatusOnMission = "on_mission"
	StatusDead      = "dead"
)

// ------------------------------------------------------------
// SERVER
// ------------------------------------------------------------

type Server struct {
	mu sync.Mutex
	db *sql.DB
}

// newServer opens the DB, runs all CSV seeders, and returns a ready Server.
func newServer(dbPath string) (*Server, error) {
	// Detect first boot so we can seed an initial rostered adventurer.
	_, statErr := os.Stat(dbPath)
	isFreshDB := os.IsNotExist(statErr)

	db, err := openDB(dbPath)
	if err != nil {
		return nil, err
	}

	s := &Server{db: db}

	// Seed all three CSVs. Order matters: baddies before missions
	// (mission templates reference baddie IDs).
	if err := s.seedAdventurers("./adventurers.csv"); err != nil {
		return nil, err
	}
	if err := s.seedBaddies("./baddies.csv"); err != nil {
		return nil, err
	}
	if err := s.seedMissionTemplates("./missions.csv"); err != nil {
		return nil, err
	}
	if err := s.deriveAndPersistMissionRanks(); err != nil {
		return nil, err
	}
	if err := s.initMissionBoard(); err != nil {
		return nil, err
	}
	if isFreshDB {
		if err := s.seedInitialRoster(); err != nil {
			return nil, err
		}
	}

	return s, nil
}

// ------------------------------------------------------------
// CSV SEEDERS
// ------------------------------------------------------------

// seedAdventurers reads adventurers.csv and upserts each row.
// IDs are expected in "A001" format; the string is stored as-is.
func (s *Server) seedAdventurers(path string) error {
	records, err := readCSV(path)
	if err != nil {
		return err
	}

	// parseInt is a local helper for the repetitive stat parsing
	parseInt := func(str string) int64 {
		v, _ := strconv.ParseInt(strings.TrimSpace(str), 10, 64)
		return v
	}

	for i, rec := range records {
		if len(rec) < 14 {
			log.Printf("seedAdventurers: row %d has %d fields (need 14), skipping", i+2, len(rec))
			continue
		}
		a := Adventurer{
			ID:     strings.TrimSpace(rec[0]),
			Name:   rec[1],
			Level:  parseInt(rec[2]),
			XP:     parseInt(rec[3]),
			BaseHP: parseInt(rec[4]),
			BaseMP: parseInt(rec[5]),
			STR:    parseInt(rec[6]),
			DEX:    parseInt(rec[7]),
			CON:    parseInt(rec[8]),
			INT:    parseInt(rec[9]),
			WIS:    parseInt(rec[10]),
			CHA:    parseInt(rec[11]),
			Isekai: parseInt(rec[12]),
			Note:   rec[13],
		}
		if err := upsertAdventurer(s.db, a); err != nil {
			log.Printf("seedAdventurers: %v", err)
		}
	}
	return nil
}

// seedBaddies reads baddies.csv and upserts each row.
// Stat columns are stored verbatim as dice expression strings.
func (s *Server) seedBaddies(path string) error {
	records, err := readCSV(path)
	if err != nil {
		return err
	}

	parseInt := func(str string) int64 {
		v, _ := strconv.ParseInt(strings.TrimSpace(str), 10, 64)
		return v
	}

	for i, rec := range records {
		if len(rec) < 14 {
			log.Printf("seedBaddies: row %d has %d fields (need 14), skipping", i+2, len(rec))
			continue
		}
		b := Baddie{
			ID:     strings.TrimSpace(rec[0]),
			Name:   rec[1],
			Level:  parseInt(rec[2]),
			HP:     strings.TrimSpace(rec[3]),
			MP:     strings.TrimSpace(rec[4]),
			STR:    strings.TrimSpace(rec[5]),
			DEX:    strings.TrimSpace(rec[6]),
			CON:    strings.TrimSpace(rec[7]),
			INT:    strings.TrimSpace(rec[8]),
			WIS:    strings.TrimSpace(rec[9]),
			CHA:    strings.TrimSpace(rec[10]),
			Atk:    strings.TrimSpace(rec[11]),
			Damage: strings.TrimSpace(rec[12]),
			Note:   rec[13],
		}
		if err := upsertBaddie(s.db, b); err != nil {
			log.Printf("seedBaddies: %v", err)
		}
	}
	return nil
}

// readCSV opens a CSV file and returns all data rows (header skipped).
// Shared by all three seeders.
func readCSV(path string) ([][]string, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()

	all, err := csv.NewReader(file).ReadAll()
	if err != nil {
		return nil, err
	}
	if len(all) < 2 {
		return nil, nil // empty file is not an error
	}
	return all[1:], nil // skip header row
}

// seedInitialRoster is run only on first DB creation.
// It spawns one random adventurer as a wandering ronin so the roster
// isn't empty on a brand-new guild.
func (s *Server) seedInitialRoster() error {
	rosterCount, err := countRosteredAdventurers(s.db)
	if err != nil {
		return err
	}
	if rosterCount > 0 {
		return nil
	}

	adv, err := pickRandomPoolAdventurer(s.db)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	}

	now := time.Now().Unix()
	expiresAt := now + RollDice(WANDER_TIMER_EXPR)
	if err := spawnWanderingAdventurer(s.db, adv.ID, expiresAt); err != nil {
		return err
	}

	log.Printf("guild: initial ronin spawned on new guild (%s %s)", adv.ID, adv.Name)
	return nil
}

// ------------------------------------------------------------
// TICK LOOP
// Called every second. Resolves any missions whose timer has expired.
// Combat resolution will be delegated to combat.go (coming next).
// ------------------------------------------------------------

func (s *Server) tick() {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := time.Now().Unix()

	gs, err := loadGuildState(s.db)
	if err != nil {
		log.Printf("tick: loadGuildState: %v", err)
		return
	}
	gs.Ticks++
	if err := s.tickMissions(now, &gs); err != nil {
		log.Printf("tick: loadAllMissionInstances: %v", err)
		return
	}

	// Run guild roster management (slot fills, wander timer expiry)
	// gs is passed by pointer so TickGuild can update NextSlotFillAt
	TickGuild(s.db, &gs)

	if err := saveGuildState(s.db, gs); err != nil {
		log.Printf("tick: saveGuildState: %v", err)
	}
}

// ------------------------------------------------------------
// MAIN
// ------------------------------------------------------------

func main() {
	srv, err := newServer("./guild.db")
	if err != nil {
		log.Fatalf("failed to start server: %v", err)
	}
	defer srv.db.Close()

	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	go func() {
		for {
			select {
			case <-ticker.C:
				srv.tick()
			case <-ctx.Done():
				return
			}
		}
	}()

	mux := registerRoutes(srv)

	httpSrv := &http.Server{
		Addr:              "127.0.0.1:8080",
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}

	go func() {
		log.Println("Listening on http://127.0.0.1:8080")
		if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("server error: %v", err)
		}
	}()

	sigc := make(chan os.Signal, 1)
	signal.Notify(sigc, syscall.SIGINT, syscall.SIGTERM)
	<-sigc

	log.Println("Shutting down...")
	cancel()
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer shutdownCancel()
	_ = httpSrv.Shutdown(shutdownCtx)
	log.Println("Server stopped.")
}

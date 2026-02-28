// combat.go — Combat resolution for Isekai Guild Master
// -------------------------------------------------------
// ENTRY POINT:  ResolveCombat(party, baddie, countExpr)
//
// FLOW:
//   1. RollDice()      — parse and roll any dice expression ("2d6+1", "10d20", etc.)
//   2. initCombat()    — roll baddie count, roll all stats, assign initiative
//   3. combatLoop()    — run rounds until one side is dead
//        baddiesTurn() — each baddie attacks (targeting logic)
//        partyTurn()   — each adventurer acts by role
//   4. buildResult()   — package survivors, log, victory flag
//
// TARGETING:
//   Baddies: tank if present, else lowest-DEX adventurer
//   Party:   focus-fire lowest-HP baddie (except healer → lowest-HP ally)
//
// HIT RESOLUTION:
//   attacker rolls d20 + attack_stat vs defender rolls d20 + defense_stat
//   attacker strictly greater → hit → roll damage → apply to HP
//   ties go to defender (miss)
//
// ALL numeric types are int64 to match Adventurer and DB types.

package main

import (
	"fmt"
	"math/rand"
	"strconv"
	"strings"
)

// ------------------------------------------------------------
// PUBLIC API
// ------------------------------------------------------------

// CombatResult is returned by ResolveCombat and consumed by the tick loop.
type CombatResult struct {
	Victory   bool         // true if all baddies died before all adventurers
	Survivors []Adventurer // adventurers still alive, with updated CurrentHP/MP
	Log       []string     // human-readable play-by-play
}

// ResolveCombat runs a complete fight to the death and returns the outcome.
//
//	party      — adventurers on the mission (with current HP/MP loaded from DB)
//	baddie     — the enemy template (dice expressions for stats)
//	countExpr  — dice expression for how many enemies spawn (e.g. "1d4+2")
func ResolveCombat(party []Adventurer, baddie Baddie, countExpr string) CombatResult {
	log := []string{}
	state := initCombat(party, baddie, countExpr, &log)
	combatLoop(&state, &log)
	return buildResult(state, log)
}

// ------------------------------------------------------------
// COMBAT STATE
// Internal structs — not persisted, exist only during ResolveCombat.
// ------------------------------------------------------------

// combatAdventurer wraps an Adventurer with ephemeral combat fields.
// We embed Adventurer so we get all its fields (STR, DEX, CurrentHP etc.)
// directly. Changes to CurrentHP here are what get written back to the DB.
type combatAdventurer struct {
	Adventurer // embedded
	Initiative int64
	Alive      bool
}

// combatBaddie is one instantiated enemy — all stats already rolled to int64.
type combatBaddie struct {
	Name       string
	HP         int64
	MP         int64
	STR        int64
	DEX        int64
	CON        int64
	INT        int64
	WIS        int64
	CHA        int64
	Atk        string // attack stat selector (STR/DEX/CON/INT/WIS/CHA)
	Damage     string // damage dice expression, rolled fresh each hit
	Initiative int64
	Alive      bool
}

// combatState holds the full live state of a fight.
type combatState struct {
	adventurers []*combatAdventurer // pointers so HP changes propagate
	baddies     []*combatBaddie
}

// ------------------------------------------------------------
// STEP 1: INIT
// ------------------------------------------------------------

func initCombat(party []Adventurer, baddie Baddie, countExpr string, log *[]string) combatState {
	state := combatState{}

	// Wrap each adventurer and roll initiative: d20 + DEX
	for _, adv := range party {
		state.adventurers = append(state.adventurers, &combatAdventurer{
			Adventurer: adv,
			Initiative: rollD20() + adv.DEX,
			Alive:      adv.CurrentHP > 0,
		})
	}

	// Roll how many baddies show up
	count := RollDice(countExpr)
	if count < 1 {
		count = 1
	}
	*log = append(*log, fmt.Sprintf("%d %s(s) appear!", count, baddie.Name))

	for i := int64(0); i < count; i++ {
		cb := rollBaddie(baddie)
		state.baddies = append(state.baddies, cb)
		*log = append(*log, fmt.Sprintf(
			"  %s #%d: HP=%d STR=%d DEX=%d INT=%d",
			cb.Name, i+1, cb.HP, cb.STR, cb.DEX, cb.INT,
		))
	}

	return state
}

// rollBaddie instantiates one baddie by rolling all its dice expressions.
func rollBaddie(b Baddie) *combatBaddie {
	dex := RollDice(b.DEX)
	return &combatBaddie{
		Name:       b.Name,
		HP:         RollDice(b.HP),
		MP:         RollDice(b.MP),
		STR:        RollDice(b.STR),
		DEX:        dex,
		CON:        RollDice(b.CON),
		INT:        RollDice(b.INT),
		WIS:        RollDice(b.WIS),
		CHA:        RollDice(b.CHA),
		Atk:        normalizeAttackStat(b.Atk),
		Damage:     b.Damage,
		Initiative: rollD20() + dex,
		Alive:      true,
	}
}

// ------------------------------------------------------------
// STEP 2: COMBAT LOOP
// ------------------------------------------------------------

func combatLoop(state *combatState, log *[]string) {
	for round := 1; round <= 100; round++ {
		*log = append(*log, fmt.Sprintf("── Round %d ──", round))

		baddiesTurn(state, log)
		if allDead(state.adventurers) {
			break
		}

		partyTurn(state, log)
		if allDeadB(state.baddies) {
			break
		}
	}
}

// baddiesTurn: each living baddie attacks the party.
func baddiesTurn(state *combatState, log *[]string) {
	for _, b := range state.baddies {
		if !b.Alive {
			continue
		}
		target := pickBaddieTarget(state.adventurers)
		if target == nil {
			break
		}
		attackKey := normalizeAttackStat(b.Atk)
		attackStat := b.statByKey(attackKey)
		defenseStat := target.statByKey(attackKey)
		resolveAttack(b.Name, attackStat, b.Damage, target.Name, defenseStat, &target.CurrentHP, log)
		if target.CurrentHP <= 0 {
			target.CurrentHP = 0
			target.Alive = false
			*log = append(*log, fmt.Sprintf("  ✝ %s has fallen!", target.Name))
		}
	}
}

// partyTurn: each living adventurer acts by their role.
func partyTurn(state *combatState, log *[]string) {
	for _, adv := range state.adventurers {
		if !adv.Alive {
			continue
		}
		switch adv.PartyRole {
		case "tank", "fighter":
			partyAttack(adv, "STR", state.baddies, log)
		case "ranger":
			partyAttack(adv, "DEX", state.baddies, log)
		case "caster":
			casterAct(adv, state.baddies, log)
		case "healer":
			healerAct(adv, state.adventurers, state.baddies, log)
		default: // "solo" — basic STR attack
			partyAttack(adv, "STR", state.baddies, log)
		}
	}
}

// ------------------------------------------------------------
// TARGETING
// ------------------------------------------------------------

// pickBaddieTarget: tank if present, else lowest-DEX living adventurer.
func pickBaddieTarget(adventurers []*combatAdventurer) *combatAdventurer {
	for _, adv := range adventurers {
		if adv.Alive && adv.PartyRole == "tank" {
			return adv
		}
	}
	var target *combatAdventurer
	for _, adv := range adventurers {
		if adv.Alive && (target == nil || adv.DEX < target.DEX) {
			target = adv
		}
	}
	return target
}

// pickPartyTarget: living baddie with the lowest HP (focus-fire).
func pickPartyTarget(baddies []*combatBaddie) *combatBaddie {
	var target *combatBaddie
	for _, b := range baddies {
		if b.Alive && (target == nil || b.HP < target.HP) {
			target = b
		}
	}
	return target
}

// pickLowestHPAlly: living adventurer with the lowest current HP.
func pickLowestHPAlly(adventurers []*combatAdventurer) *combatAdventurer {
	var target *combatAdventurer
	for _, adv := range adventurers {
		if adv.Alive && (target == nil || adv.CurrentHP < target.CurrentHP) {
			target = adv
		}
	}
	return target
}

// ------------------------------------------------------------
// ACTIONS
// ------------------------------------------------------------

// partyAttack: standard physical attack using a selected stat key.
// Adventurer attacks are symmetric: attack stat and defense stat use the same key.
func partyAttack(adv *combatAdventurer, attackKey string, baddies []*combatBaddie, log *[]string) {
	target := pickPartyTarget(baddies)
	if target == nil {
		return
	}
	key := normalizeAttackStat(attackKey)
	attackStat := adv.statByKey(key)
	defenseStat := target.statByKey(key)
	resolveAttack(adv.Name, attackStat, "1d8", target.Name, defenseStat, &target.HP, log)
	if target.HP <= 0 {
		target.HP = 0
		target.Alive = false
		*log = append(*log, fmt.Sprintf("  ✝ %s is defeated!", target.Name))
	}
}

// casterAct: uses MP to power a spell. Each MP spent adds 1 to damage.
// If MP is exactly 0, falls back to a DEX basic attack.
func casterAct(adv *combatAdventurer, baddies []*combatBaddie, log *[]string) {
	if adv.CurrentMP == 0 {
		*log = append(*log, fmt.Sprintf("  %s is out of MP and strikes with DEX!", adv.Name))
		partyAttack(adv, "DEX", baddies, log)
		return
	}

	target := pickPartyTarget(baddies)
	if target == nil {
		return
	}

	// Spend up to 5 MP per cast (or whatever is available)
	mpSpend := int64(5)
	if adv.CurrentMP < mpSpend {
		mpSpend = adv.CurrentMP
	}
	adv.CurrentMP -= mpSpend

	// Base spell damage: 1d6 + MP spent
	baseDmg := RollDice("1d6") + mpSpend
	damageExpr := fmt.Sprintf("%d", baseDmg)

	action := "casts a spell at"
	*log = append(*log, fmt.Sprintf("  %s %s %s (MP spent: %d)", adv.Name, action, target.Name, mpSpend))

	resolveAttack(adv.Name, adv.INT, damageExpr, target.Name, target.statByKey("INT"), &target.HP, log)
	if target.HP <= 0 {
		target.HP = 0
		target.Alive = false
		*log = append(*log, fmt.Sprintf("  ✝ %s is defeated!", target.Name))
	}
}

// healerAct: rolls WIS, heals the lowest-HP ally.
// If MP is exactly 0, falls back to a DEX basic attack.
func healerAct(adv *combatAdventurer, allies []*combatAdventurer, baddies []*combatBaddie, log *[]string) {
	if adv.CurrentMP == 0 {
		*log = append(*log, fmt.Sprintf("  %s is out of MP and strikes with DEX!", adv.Name))
		partyAttack(adv, "DEX", baddies, log)
		return
	}

	// Spend MP to heal
	mpSpend := int64(3)
	if adv.CurrentMP < mpSpend {
		*log = append(*log, fmt.Sprintf("  %s lacks enough MP to heal.", adv.Name))
		return
	}
	adv.CurrentMP -= mpSpend

	target := pickLowestHPAlly(allies)
	if target == nil {
		return
	}

	// Healing amount: d8 + WIS modifier
	healAmount := RollDice("1d8") + adv.WIS
	target.CurrentHP += healAmount
	// Cap at base HP max
	if target.CurrentHP > target.BaseHP {
		target.CurrentHP = target.BaseHP
	}

	*log = append(*log, fmt.Sprintf(
		"  %s heals %s for %d HP (now %d/%d)",
		adv.Name, target.Name, healAmount, target.CurrentHP, target.BaseHP,
	))
}

// ------------------------------------------------------------
// HIT RESOLUTION
// ------------------------------------------------------------

// resolveAttack handles one attack roll and applies damage on a hit.
// Both attacker and defender roll d20 + their relevant stat.
// Strictly greater wins; ties go to defender.
// defenderHP is modified in place — works for both adventurers and baddies
// since both now use *int64.
func resolveAttack(
	attackerName string, attackStat int64, damageExpr string,
	defenderName string, defenseStat int64,
	defenderHP *int64,
	log *[]string,
) {
	attackRoll := rollD20() + attackStat
	defenseRoll := rollD20() + defenseStat

	if attackRoll > defenseRoll {
		damage := RollDice(damageExpr)
		*defenderHP -= damage
		*log = append(*log, fmt.Sprintf(
			"  %s hits %s for %d dmg (roll %d vs %d)",
			attackerName, defenderName, damage, attackRoll, defenseRoll,
		))
	} else {
		*log = append(*log, fmt.Sprintf(
			"  %s misses %s (roll %d vs %d)",
			attackerName, defenderName, attackRoll, defenseRoll,
		))
	}
}

// ------------------------------------------------------------
// STEP 3: BUILD RESULT
// ------------------------------------------------------------

func buildResult(state combatState, log []string) CombatResult {
	victory := !allDead(state.adventurers) && allDeadB(state.baddies)

	var survivors []Adventurer
	for _, adv := range state.adventurers {
		if adv.Alive {
			survivors = append(survivors, adv.Adventurer)
		}
	}

	if victory {
		log = append(log, "🏆 Victory!")
	} else {
		log = append(log, "💀 Defeat.")
	}

	return CombatResult{Victory: victory, Survivors: survivors, Log: log}
}

// ------------------------------------------------------------
// DICE ROLLING
// ------------------------------------------------------------

// RollDice parses and evaluates a dice expression string.
// Exported so main.go can call it for mission duration and gold rolls.
//
// Supported formats:
//
//	"20"     → fixed value 20
//	"1d6"    → 1 six-sided die
//	"2d6+3"  → 2d6 plus 3
//	"10d20"  → 10 twenty-sided dice summed
//	"1d4-1"  → 1d4 minus 1 (minimum 0)
func RollDice(expr string) int64 {
	expr = strings.TrimSpace(strings.ToLower(expr))
	if expr == "" {
		return 0
	}

	// Split off trailing modifier (+N or -N)
	mod := int64(0)
	if idx := strings.LastIndexAny(expr, "+-"); idx > 0 {
		mod, _ = strconv.ParseInt(expr[idx:], 10, 64)
		expr = expr[:idx]
	}

	if dIdx := strings.Index(expr, "d"); dIdx >= 0 {
		num, _ := strconv.ParseInt(expr[:dIdx], 10, 64)
		sides, _ := strconv.ParseInt(expr[dIdx+1:], 10, 64)
		if num < 1 {
			num = 1
		}
		if sides < 1 {
			return max64(0, mod)
		}
		total := int64(0)
		for i := int64(0); i < num; i++ {
			total += rand.Int63n(sides) + 1
		}
		return max64(0, total+mod)
	}

	// Plain integer
	val, _ := strconv.ParseInt(expr, 10, 64)
	return max64(0, val+mod)
}

// rollD20 rolls one d20, returns int64 to avoid casting everywhere.
func rollD20() int64 {
	return rand.Int63n(20) + 1
}

// max64 returns the larger of two int64 values.
// (math.Max works on float64; this avoids the conversion.)
func max64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

func normalizeAttackStat(s string) string {
	switch strings.ToUpper(strings.TrimSpace(s)) {
	case "STR", "DEX", "CON", "INT", "WIS", "CHA":
		return strings.ToUpper(strings.TrimSpace(s))
	default:
		return "DEX"
	}
}

func (b *combatBaddie) statByKey(key string) int64 {
	switch normalizeAttackStat(key) {
	case "STR":
		return b.STR
	case "CON":
		return b.CON
	case "INT":
		return b.INT
	case "WIS":
		return b.WIS
	case "CHA":
		return b.CHA
	default:
		return b.DEX
	}
}

func (a *combatAdventurer) statByKey(key string) int64 {
	switch normalizeAttackStat(key) {
	case "STR":
		return a.STR
	case "CON":
		return a.CON
	case "INT":
		return a.INT
	case "WIS":
		return a.WIS
	case "CHA":
		return a.CHA
	default:
		return a.DEX
	}
}

// ------------------------------------------------------------
// HELPERS
// ------------------------------------------------------------

func allDead(advs []*combatAdventurer) bool {
	for _, a := range advs {
		if a.Alive {
			return false
		}
	}
	return true
}

func allDeadB(baddies []*combatBaddie) bool {
	for _, b := range baddies {
		if b.Alive {
			return false
		}
	}
	return true
}

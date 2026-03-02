// dice.go — Shared dice expression rolling helpers
// -------------------------------------------------

package main

import (
	"math/rand"
	"strconv"
	"strings"
)

// RollDice parses and evaluates a dice expression string.
//
// Supported formats:
//
//	"20"     -> fixed value 20
//	"1d6"    -> 1 six-sided die
//	"2d6+3"  -> 2d6 plus 3
//	"10d20"  -> 10 twenty-sided dice summed
//	"1d4-1"  -> 1d4 minus 1 (minimum 0)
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
			return maxInt64(0, mod)
		}
		total := int64(0)
		for i := int64(0); i < num; i++ {
			total += rand.Int63n(sides) + 1
		}
		return maxInt64(0, total+mod)
	}

	// Plain integer
	val, _ := strconv.ParseInt(expr, 10, 64)
	return maxInt64(0, val+mod)
}

// rollD20 is a small hot-path helper for combat hit checks.
func rollD20() int64 {
	return rand.Int63n(20) + 1
}

func maxInt64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

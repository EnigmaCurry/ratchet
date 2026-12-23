package model

import (
	"errors"
	"math"
	"testing"
	"time"
)

func TestValidateGrantBudget(t *testing.T) {
	cases := []struct {
		name       string
		limit      int64
		period     string
		wantLimit  int64
		wantPeriod string
		wantErr    bool
	}{
		{"unlimited empty", 0, "", 0, "", false},
		{"unlimited with valid period normalizes", 0, "day", 0, "", false},
		{"unlimited with invalid period errors", 0, "week", 0, "", true},
		{"daily", 500_000, "DAY", 500_000, BudgetPeriodDay, false},
		{"monthly", 2_000_000, " month ", 2_000_000, BudgetPeriodMonth, false},
		{"max cap ok", MaxGrantBudgetTokens, "month", MaxGrantBudgetTokens, BudgetPeriodMonth, false},
		{"above max cap", MaxGrantBudgetTokens + 1, "day", 0, "", true},
		{"negative limit", -1, "day", 0, "", true},
		{"positive limit missing period", 1000, "", 0, "", true},
		{"invalid period", 1000, "year", 0, "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotL, gotP, err := ValidateGrantBudget(tc.limit, tc.period)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got (%d, %q)", gotL, gotP)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if gotL != tc.wantLimit || gotP != tc.wantPeriod {
				t.Fatalf("got (%d, %q), want (%d, %q)", gotL, gotP, tc.wantLimit, tc.wantPeriod)
			}
		})
	}
}

func TestParseBudgetSpec(t *testing.T) {
	cases := []struct {
		in         string
		wantLimit  int64
		wantPeriod string
		wantErr    bool
	}{
		{"", 0, "", false},
		{"0", 0, "", false},
		{"unlimited", 0, "", false},
		{"none", 0, "", false},
		{"500k/day", 500_000, BudgetPeriodDay, false},
		{"2M/month", 2_000_000, BudgetPeriodMonth, false},
		{"1.5m/mo", 1_500_000, BudgetPeriodMonth, false},
		{"100,000/daily", 100_000, BudgetPeriodDay, false},
		{"2.5k/d", 2_500, BudgetPeriodDay, false},
		{"1b/month", 1_000_000_000, BudgetPeriodMonth, false},
		{"-100/day", 0, "", true},
		{"+100/day", 0, "", true},
		{"1.+5k/day", 0, "", true},
		{"0/day", 0, "", true},
		{"100/week", 0, "", true},
		{"100.5/day", 0, "", true},
		{"999999999999999999/day", 0, "", true},
		{"500k", 0, "", true},
	}
	for _, tc := range cases {
		t.Run(tc.in, func(t *testing.T) {
			gotL, gotP, err := ParseBudgetSpec(tc.in)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("ParseBudgetSpec(%q) = (%d, %q), want error", tc.in, gotL, gotP)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseBudgetSpec(%q) unexpected error: %v", tc.in, err)
			}
			if gotL != tc.wantLimit || gotP != tc.wantPeriod {
				t.Fatalf("ParseBudgetSpec(%q) = (%d, %q), want (%d, %q)", tc.in, gotL, gotP, tc.wantLimit, tc.wantPeriod)
			}
		})
	}
}

func TestBudgetPeriodWindow(t *testing.T) {
	now := time.Date(2028, 2, 28, 15, 30, 0, 0, time.UTC) // leap year!
	pk, from, to, reset, ok := BudgetPeriodWindow(BudgetPeriodDay, now)
	if !ok || pk != "day:2028-02-28" || from != "2028-02-28" || to != "2028-02-28" || !reset.Equal(time.Date(2028, 2, 29, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("day window mismatch: pk=%q from=%q to=%q reset=%v ok=%v", pk, from, to, reset, ok)
	}
	pk, from, to, reset, ok = BudgetPeriodWindow(BudgetPeriodMonth, now)
	if !ok || pk != "month:2028-02" || from != "2028-02-01" || to != "2028-02-29" || !reset.Equal(time.Date(2028, 3, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("month leap window mismatch: pk=%q from=%q to=%q reset=%v ok=%v", pk, from, to, reset, ok)
	}
	dec := time.Date(2026, 12, 31, 23, 59, 0, 0, time.UTC)
	pk, from, to, reset, ok = BudgetPeriodWindow(BudgetPeriodMonth, dec)
	if !ok || pk != "month:2026-12" || from != "2026-12-01" || to != "2026-12-31" || !reset.Equal(time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("dec month window mismatch: pk=%q from=%q to=%q reset=%v ok=%v", pk, from, to, reset, ok)
	}
}

func TestReachedBudgetThresholdPct(t *testing.T) {
	if ReachedBudgetThresholdPct(79, 100, 80) {
		t.Fatal("79/100 should not reach 80%")
	}
	if !ReachedBudgetThresholdPct(80, 100, 80) {
		t.Fatal("80/100 should reach 80%")
	}
	if !ReachedBudgetThresholdPct(MaxGrantBudgetTokens, MaxGrantBudgetTokens, 100) {
		t.Fatal("MaxGrantBudgetTokens at 100% failed")
	}
	// Overflow safety near math.MaxInt64:
	if !ReachedBudgetThresholdPct(math.MaxInt64-1, math.MaxInt64, 99) {
		t.Fatal("near-MaxInt64 99% check failed")
	}
	if ReachedBudgetThresholdPct(math.MaxInt64/2, math.MaxInt64, 80) {
		t.Fatal("half MaxInt64 should not reach 80%")
	}
}

func TestGrantBudgetExceededErrorClassification(t *testing.T) {
	err := &GrantBudgetExceededError{
		BotID:        "b1",
		ModelRowID:   "m1",
		ModelLabel:   "Shared Qwen",
		BudgetPeriod: BudgetPeriodDay,
		TokenLimit:   1000,
		TokensUsed:   1050,
		ResetAt:      time.Date(2026, 6, 2, 0, 0, 0, 0, time.UTC),
	}
	if !errors.Is(err, ErrGrantBudgetExceeded) {
		t.Fatal("expected errors.Is ErrGrantBudgetExceeded")
	}
	if errors.Is(err, ErrBotModelUnavailable) || errors.Is(err, ErrNoLLMConfigured) {
		t.Fatal("GrantBudgetExceededError must not match ErrBotModelUnavailable or ErrNoLLMConfigured")
	}
}

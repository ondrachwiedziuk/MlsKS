package main

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Money is an amount in hundredths of the currency unit.
type Money int64

const maxMoney Money = 1_000_000_00

var errMoney = errors.New("enter an amount such as 120 or 12,50")

// ParseMoney reads a non-negative amount with at most two decimals. Both "," and "." work.
func ParseMoney(s string) (Money, error) {
	s = strings.NewReplacer(" ", "", "\u00a0", "", ",", ".").Replace(s)
	whole, frac, hasFrac := strings.Cut(s, ".")
	if whole == "" || len(whole) > 9 || len(frac) > 2 || (hasFrac && frac == "") {
		return 0, errMoney
	}
	digits := whole + (frac + "00")[:2]
	for _, c := range digits {
		if c < '0' || c > '9' {
			return 0, errMoney
		}
	}
	n, err := strconv.ParseInt(digits, 10, 64)
	if err != nil {
		return 0, errMoney
	}
	if Money(n) > maxMoney {
		return 0, fmt.Errorf("the largest possible amount is %s", maxMoney)
	}
	return Money(n), nil
}

// String formats the amount the Czech way: "1 234,50", without decimals when they are zero.
func (m Money) String() string {
	sign := ""
	if m < 0 {
		sign, m = "−", -m
	}
	whole := strconv.FormatInt(int64(m/100), 10)
	for i := len(whole) - 3; i > 0; i -= 3 {
		whole = whole[:i] + "\u00a0" + whole[i:]
	}
	if m%100 != 0 {
		return fmt.Sprintf("%s%s,%02d", sign, whole, m%100)
	}
	return sign + whole
}

// Signed is String with an explicit plus.
func (m Money) Signed() string {
	if m > 0 {
		return "+" + m.String()
	}
	return m.String()
}

func (m Money) Neg() Money { return -m }

// UnmarshalJSON reads a plain JSON number such as 15 or 12.5.
func (m *Money) UnmarshalJSON(b []byte) error {
	v, err := ParseMoney(string(b))
	if err != nil {
		return fmt.Errorf("invalid price %s", b)
	}
	*m = v
	return nil
}

// splitEqually divides total into n shares that differ by at most 0,01 and add up exactly.
func splitEqually(total Money, n int) []Money {
	shares := make([]Money, n)
	for i := range shares {
		shares[i] = total / Money(n)
		if Money(i) < total%Money(n) {
			shares[i]++
		}
	}
	return shares
}

// saunaCap is the longest time anyone pays for in one visit.
const saunaCap = 2 * time.Hour

// saunaPrice charges for the exact time spent, up to saunaCap, rounded to 0,01.
func saunaPrice(perHour Money, d time.Duration) Money {
	seconds := int64(min(max(d, 0), saunaCap) / time.Second)
	return Money((int64(perHour)*seconds + 1800) / 3600)
}

func formatDuration(d time.Duration) string {
	minutes := int(d.Round(time.Minute) / time.Minute)
	if minutes < 60 {
		return fmt.Sprintf("%d min", minutes)
	}
	if minutes%60 == 0 {
		return fmt.Sprintf("%d h", minutes/60)
	}
	return fmt.Sprintf("%d h %d min", minutes/60, minutes%60)
}

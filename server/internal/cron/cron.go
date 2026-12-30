// Package cron reads the schedules of jobs: five fields (minute, hour, day of month, month, day of week) in UTC, with numbers,
// *, lists, ranges and steps, but no names. Port of app/cronspec.py.
package cron

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/seaburr/picopaas/server/internal/pyval"
)

const Max = 100 // characters

var fields = []struct {
	name   string
	lo, hi int
}{{"minute", 0, 59}, {"hour", 0, 23}, {"day of month", 1, 31}, {"month", 1, 12}, {"day of week", 0, 7}}

// number reads digits. One that is too large for an int is out of every field's range, so its value doesn't matter.
func number(s string) (int, bool) {
	if s == "" || strings.Trim(s, "0123456789") != "" {
		return 0, false
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		n = 1 << 30
	}
	return n, true
}

func field(text, name string, lo, hi int) (on []int, err error) {
	bad := func(format string, args ...any) ([]int, error) {
		return nil, fmt.Errorf("The %s field "+format, append([]any{name}, args...)...)
	}
	for part := range strings.SplitSeq(text, ",") {
		if part == "" {
			return bad("has an empty list entry.")
		}
		span, every, stepped := strings.Cut(part, "/")
		step := 1
		if stepped {
			var ok bool
			if step, ok = number(every); !ok {
				return bad("has a bad step.")
			}
			if step < 1 {
				return bad("has a step below 1.")
			}
		}
		from, to, ranged := strings.Cut(span, "-")
		a, b := lo, hi
		switch {
		case span == "*":
		case ranged:
			var ok1, ok2 bool
			a, ok1 = number(from)
			if b, ok2 = number(to); !ok1 || !ok2 {
				return bad("has a bad range.")
			}
		default:
			var ok bool
			if a, ok = number(span); !ok {
				return bad("must use numbers, *, lists, ranges or steps.")
			}
			if !stepped { // 5/15 is every 15 from 5 on
				b = a
			}
		}
		if a < lo || b > hi || a > b {
			return bad("is out of range (%d-%d).", lo, hi)
		}
		for n := a; n <= b; n += step {
			on = append(on, n)
		}
	}
	slices.Sort(on)
	return slices.Compact(on), nil
}

func split(schedule string) []string { return strings.FieldsFunc(schedule, pyval.Space) }

// Parse returns the numbers that each field stands for. Its errors are for users.
func Parse(schedule string) ([][]int, error) {
	if utf8.RuneCountInString(schedule) > Max {
		return nil, errors.New("The schedule is too long.")
	}
	parts := split(schedule)
	if len(parts) != len(fields) {
		return nil, errors.New("A schedule needs five fields: minute hour day-of-month month day-of-week.")
	}
	out := make([][]int, len(fields))
	for i, f := range fields {
		var err error
		if out[i], err = field(parts[i], f.name, f.lo, f.hi); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// Validate returns the schedule with single spaces, and refuses one that fires more often than every `every` minutes. Only
// minute and hour count for that, as if it fired every day: the other fields can only make gaps longer.
func Validate(schedule string, every int) (string, error) {
	on, err := Parse(schedule)
	if err != nil {
		return "", err
	}
	const day = 24 * 60
	gap, minutes, hours := day, on[0], on[1]
	last := hours[len(hours)-1]*60 + minutes[len(minutes)-1] - day // of the day before
	for _, h := range hours {
		for _, m := range minutes {
			gap, last = min(gap, h*60+m-last), h*60+m
		}
	}
	if gap < every {
		return "", fmt.Errorf("That schedule can fire every %d minute(s). The shortest allowed interval is %d minutes.", gap, every)
	}
	return strings.Join(split(schedule), " "), nil
}

// Effective is the schedule that an app's job really has. Most schedules start at minute 0; so that not all apps' jobs start
// at once, that minute is moved by up to `spread` minutes, always the same for one app.
func Effective(schedule string, app int64, spread int) string {
	parts := split(schedule)
	if spread <= 1 || len(parts) != len(fields) {
		return schedule
	}
	sum := sha256.Sum256([]byte(strconv.FormatInt(app, 10)))
	shift := int(new(big.Int).Mod(new(big.Int).SetBytes(sum[:]), big.NewInt(int64(spread))).Int64())
	if every, ok := strings.CutPrefix(parts[0], "*/"); ok {
		// a step that doesn't divide the hour has a shorter gap at its end, which a shift could make too short (K236)
		if step, ok := number(every); ok && step > 0 && 60%step == 0 && shift%step != 0 {
			parts[0] = fmt.Sprintf("%d-59/%d", shift%step, step)
		}
	} else if parts[0] == "0" {
		parts[0] = strconv.Itoa(shift)
	}
	return strings.Join(parts, " ")
}

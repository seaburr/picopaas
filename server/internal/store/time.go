package store

import (
	"database/sql/driver"
	"fmt"
	"time"
)

// Time is a DATETIME column: naive UTC, microseconds, in the text form SQLAlchemy writes, so both servers read each
// other's rows on SQLite as well as MySQL.
type Time struct {
	time.Time
	Valid bool // false = NULL
}

const layout = "2006-01-02 15:04:05.000000"

// At wraps t; Now is the current time.
func At(t time.Time) Time { return Time{t.UTC().Truncate(time.Microsecond), true} }
func Now() Time           { return At(time.Now()) }

func (t Time) Value() (driver.Value, error) {
	if !t.Valid {
		return nil, nil
	}
	return t.UTC().Format(layout), nil
}

func (t *Time) Scan(src any) error {
	var s string
	switch x := src.(type) {
	case nil:
		*t = Time{}
		return nil
	case time.Time:
		*t = At(x)
		return nil
	case []byte:
		s = string(x)
	case string:
		s = x
	default:
		return fmt.Errorf("store: can't read a time from %T", src)
	}
	v, err := time.Parse("2006-01-02 15:04:05", s) // accepts a fraction
	if err != nil {
		return fmt.Errorf("store: bad time in the database: %w", err)
	}
	*t = At(v)
	return nil
}

// JSON is the pydantic form of a naive datetime: no offset, six fraction digits or none. A NULL is nil.
func (t Time) JSON() any {
	if !t.Valid {
		return nil
	}
	if t.Nanosecond() == 0 {
		return t.UTC().Format("2006-01-02T15:04:05")
	}
	return t.UTC().Format("2006-01-02T15:04:05.000000")
}

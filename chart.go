package main

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

// DayUsage is one UTC day of traffic across all keys.
type DayUsage struct {
	Day      time.Time
	Requests int64
	Tokens   int64
}

// DailyUsage returns the last n UTC days (oldest first), zeros included.
func (s *Store) DailyUsage(now time.Time, n int) ([]DayUsage, error) {
	first := dayStart(now).AddDate(0, 0, -(n - 1))
	rows, err := s.db.Query(`SELECT ts / 86400000, COUNT(*), COALESCE(SUM(prompt_tokens + completion_tokens), 0)
		FROM usage WHERE ts >= ? GROUP BY ts / 86400000`, first.UnixMilli())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	byDay := map[int64]DayUsage{}
	for rows.Next() {
		var d, reqs, toks int64
		if err := rows.Scan(&d, &reqs, &toks); err != nil {
			return nil, err
		}
		byDay[d] = DayUsage{Requests: reqs, Tokens: toks}
	}
	out := make([]DayUsage, n)
	for i := range out {
		day := first.AddDate(0, 0, i)
		u := byDay[day.UnixMilli()/86400000]
		u.Day = day
		out[i] = u
	}
	return out, rows.Err()
}

type chartBar struct {
	Path       string // empty for a zero day
	SlotX      float64
	SlotW      float64
	Tip        string
	DayLabel   string
	Tokens     int64
	Requests   int64
	IsToday    bool
	ValueLabel string // only on the largest bar
	LabelX     float64
	LabelY     float64
}

type chartGrid struct {
	Y     float64
	Label string
}

type usageChart struct {
	W, H, Base  float64
	Bars        []chartBar
	Grid        []chartGrid
	TotalTokens int64
	TotalReqs   int64
	Empty       bool
	FirstLabel  string
	FirstLabelX float64
	LastLabelX  float64
}

const (
	chartW    = 720.0
	chartH    = 170.0
	chartLeft = 44.0 // room for y labels
	chartTop  = 18.0
	chartBase = 146.0
	barMaxW   = 24.0
	barRadius = 4.0
)

// niceCeil rounds up to 1, 2 or 5 times a power of ten.
func niceCeil(v float64) float64 {
	if v <= 0 {
		return 1
	}
	p := math.Pow(10, math.Floor(math.Log10(v)))
	for _, m := range []float64{1, 2, 5, 10} {
		if m*p >= v {
			return m * p
		}
	}
	return 10 * p
}

// compact formats axis numbers: 950, 1.5K, 20K, 3M.
func compact(v float64) string {
	short := func(x float64, unit string) string {
		digits := 1
		if x >= 100 {
			digits = 0
		}
		s := strconv.FormatFloat(x, 'f', digits, 64)
		s = strings.TrimSuffix(s, ".0")
		return s + unit
	}
	switch {
	case v >= 1e6:
		return short(v/1e6, "M")
	case v >= 1e4:
		return short(v/1e3, "K")
	}
	return fmtInt(int64(v))
}

func buildChart(days []DayUsage, now time.Time) usageChart {
	c := usageChart{W: chartW, H: chartH, Base: chartBase}
	var maxTok int64
	maxIdx := -1
	for i, d := range days {
		c.TotalTokens += d.Tokens
		c.TotalReqs += d.Requests
		if d.Tokens > maxTok {
			maxTok, maxIdx = d.Tokens, i
		}
	}
	c.Empty = c.TotalReqs == 0
	top := niceCeil(float64(maxTok))
	plotH := chartBase - chartTop
	for _, f := range []float64{0, 0.5, 1} {
		c.Grid = append(c.Grid, chartGrid{Y: chartBase - f*plotH, Label: compact(top * f)})
	}
	slot := (chartW - chartLeft) / float64(len(days))
	barW := math.Min(barMaxW, slot-8)
	today := dayStart(now)
	for i, d := range days {
		x0 := chartLeft + float64(i)*slot
		b := chartBar{
			SlotX: x0, SlotW: slot, Tokens: d.Tokens, Requests: d.Requests,
			IsToday:  d.Day.Equal(today),
			DayLabel: d.Day.Format("Jan 2"),
		}
		when := d.Day.Format("Mon Jan 2")
		if b.IsToday {
			when = "Today"
		}
		b.Tip = fmt.Sprintf("%s · %s tokens · %s requests", when, fmtInt(d.Tokens), fmtInt(d.Requests))
		if d.Tokens > 0 {
			h := float64(d.Tokens) / top * plotH
			if h < 2 {
				h = 2 // a non-zero day stays visible
			}
			x := x0 + (slot-barW)/2
			y := chartBase - h
			r := math.Min(barRadius, h)
			b.Path = fmt.Sprintf("M%.1f %.1fV%.1fQ%.1f %.1f %.1f %.1fH%.1fQ%.1f %.1f %.1f %.1fV%.1fZ",
				x, chartBase, y+r, x, y, x+r, y, x+barW-r, x+barW, y, x+barW, y+r, chartBase)
			if i == maxIdx {
				b.ValueLabel, b.LabelX, b.LabelY = compact(float64(d.Tokens)), x+barW/2, y-5
			}
		}
		c.Bars = append(c.Bars, b)
	}
	if len(days) > 0 {
		c.FirstLabel = days[0].Day.Format("Jan 2")
		c.FirstLabelX = chartLeft + slot/2
		c.LastLabelX = chartLeft + (float64(len(days))-0.5)*slot
	}
	return c
}

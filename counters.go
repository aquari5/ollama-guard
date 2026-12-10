package main

import (
	"sync"
	"time"
)

// dayCounters keeps today's request and token totals per key in memory, so
// checking a daily limit does not have to count the usage log on every
// request. Each key's totals are loaded from the database the first time
// they are needed on a given (UTC) day, so restarts lose nothing.
type dayCounters struct {
	mu    sync.Mutex
	store *Store
	keys  map[int64]*keyDay
}

type keyDay struct {
	day          time.Time
	reqs, tokens int64
}

func newDayCounters(st *Store) *dayCounters {
	return &dayCounters{store: st, keys: map[int64]*keyDay{}}
}

// entry must be called with mu held.
func (c *dayCounters) entry(keyID int64, now time.Time) (*keyDay, error) {
	today := dayStart(now)
	if kd, ok := c.keys[keyID]; ok && kd.day.Equal(today) {
		return kd, nil
	}
	reqs, tokens, err := c.store.UsageSince(keyID, today)
	if err != nil {
		return nil, err
	}
	kd := &keyDay{day: today, reqs: reqs, tokens: tokens}
	c.keys[keyID] = kd
	return kd, nil
}

// Today returns the key's requests and tokens so far today.
func (c *dayCounters) Today(keyID int64, now time.Time) (reqs, tokens int64, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	kd, err := c.entry(keyID, now)
	if err != nil {
		return 0, 0, err
	}
	return kd.reqs, kd.tokens, nil
}

// Reserve checks a key's daily limits and, if the request may go ahead,
// counts it at once, so a burst of parallel requests cannot overshoot the
// request limit. It returns "" when allowed, otherwise the refusal code.
func (c *dayCounters) Reserve(keyID int64, now time.Time, rpd, tpd int64) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	kd, err := c.entry(keyID, now)
	if err != nil {
		return "", err
	}
	if rpd > 0 && kd.reqs >= rpd {
		return "daily_requests", nil
	}
	if tpd > 0 && kd.tokens >= tpd {
		return "daily_tokens", nil
	}
	kd.reqs++
	return "", nil
}

// AddTokens records the tokens of a finished request. at is when the request
// started, so one that straddles midnight counts for the day it began, like
// in the usage log. Requests themselves are counted by Reserve.
func (c *dayCounters) AddTokens(keyID int64, at time.Time, tokens int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	kd, ok := c.keys[keyID]
	if !ok || !kd.day.Equal(dayStart(at)) {
		return // not loaded for that day; the next lookup reads the log
	}
	kd.tokens += tokens
}

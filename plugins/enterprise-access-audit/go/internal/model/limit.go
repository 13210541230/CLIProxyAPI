package model

import (
	"database/sql/driver"
	"fmt"
)

// An empty mode inherits the global policy. A zero queue disables waiting.
type Limit struct {
	Mode       string `json:"mode"`
	Seconds    int    `json:"seconds"`
	Successes  int    `json:"successes"`
	Concurrent int    `json:"concurrent"`
	Wait       int    `json:"wait"`
	Queue      int    `json:"queue"`
}

func (l Limit) Validate() error {
	switch l.Mode {
	case "", "off":
		return nil
	case "custom":
	default:
		return fmt.Errorf("invalid client key limit mode")
	}
	if l.Seconds < 1 || l.Seconds > 3600 || l.Successes < 0 || l.Successes > 10000 || l.Concurrent < 0 || l.Concurrent > 1000 || (l.Concurrent == 0 && l.Successes == 0) {
		return fmt.Errorf("invalid success window or concurrency limit")
	}
	if l.Wait < 0 || l.Wait > 60 || l.Queue < 0 || l.Queue > 100 || (l.Queue == 0) != (l.Wait == 0) {
		return fmt.Errorf("queue and wait must both be zero or both positive (max 100 requests, 60 seconds)")
	}
	return nil
}

func (l Limit) Value() (driver.Value, error) {
	if err := l.Validate(); err != nil {
		return nil, err
	}
	if l.Mode != "custom" {
		return l.Mode, nil
	}
	return fmt.Sprintf("custom %d %d %d %d %d", l.Seconds, l.Successes, l.Concurrent, l.Wait, l.Queue), nil
}

func (l *Limit) Scan(src any) error {
	value, ok := src.(string)
	if !ok {
		return fmt.Errorf("invalid limit storage type")
	}
	*l = Limit{Mode: value}
	if value == "" || value == "off" {
		return nil
	}
	if _, err := fmt.Sscanf(value, "custom %d %d %d %d %d", &l.Seconds, &l.Successes, &l.Concurrent, &l.Wait, &l.Queue); err != nil {
		return err
	}
	l.Mode = "custom"
	return l.Validate()
}

type LimitAudit struct {
	Limit     Limit  `json:"policy"`
	WaitMS    int64  `json:"wait_ms"`
	Decision  string `json:"decision"`
	Counted   bool   `json:"counted"`
	Successes int    `json:"successes"`
}

package models

import "time"

type WorkingHours struct {
	ID           uint      `gorm:"primaryKey" json:"id"`
	TechnicianID uint      `gorm:"uniqueIndex:idx_working_hours_tech_day" json:"technician_id"`
	DayOfWeek    int       `gorm:"uniqueIndex:idx_working_hours_tech_day" json:"dayOfWeek"` // 0=Sunday … 6=Saturday
	Enabled      bool      `json:"enabled"`
	StartTime    string    `json:"startTime"` // "09:00"
	EndTime      string    `json:"endTime"`   // "17:00"
	SlotMinutes  int       `json:"slotMinutes"`
	CreatedAt    time.Time `json:"created_at"`
	UpdatedAt    time.Time `json:"updated_at"`
}

// TimeOff blocks one specific date (holiday, sick day, …).
type TimeOff struct {
	ID           uint      `gorm:"primaryKey" json:"id"`
	TechnicianID uint      `gorm:"index" json:"technician_id"`
	Date         string    `gorm:"index" json:"date"` // "2026-12-24"
	Reason       string    `json:"reason"`
	CreatedAt    time.Time `json:"created_at"`
}

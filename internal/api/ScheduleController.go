package api

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata" 

	"OneFixAL/internal/db"
	"OneFixAL/internal/models"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

const (
	bookingHorizonDays = 30 // how far ahead a client can book
	minLeadMinutes     = 60 // a slot must start at least this far in the future
)

// All schedules are in Albanian time, whatever timezone the server runs in.
var appLocation = func() *time.Location {
	loc, err := time.LoadLocation("Europe/Tirane")
	if err != nil {
		return time.UTC
	}
	return loc
}()

var scheduleDayNames = []string{"Sunday", "Monday", "Tuesday", "Wednesday", "Thursday", "Friday", "Saturday"}

// ── helpers ──────────────────────────────────────────────────────

type SlotRange struct {
	Start string `json:"start"`
	End   string `json:"end"`
}

func hhmmToMinutes(hhmm string) (int, bool) {
	parts := strings.Split(hhmm, ":")
	if len(parts) != 2 {
		return 0, false
	}
	h, err1 := strconv.Atoi(parts[0])
	m, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil || h < 0 || h > 23 || m < 0 || m > 59 {
		return 0, false
	}
	return h*60 + m, true
}

func minutesToHHMM(m int) string {
	return fmt.Sprintf("%02d:%02d", m/60, m%60)
}

func scheduleUserID(c *gin.Context) (uint, bool) {
	v, exists := c.Get("userID")
	if !exists {
		return 0, false
	}
	switch id := v.(type) {
	case uint:
		return id, true
	case float64:
		return uint(id), true
	}
	return 0, false
}

func isDuplicateKeyError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "23505") || strings.Contains(msg, "duplicate key")
}

func startOfDay(t time.Time) time.Time {
	t = t.In(appLocation)
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, appLocation)
}

// freeSlotsForDate returns the bookable slots of one technician on one date:
// working hours for that weekday, minus days off, minus slots that overlap an
// active booking, minus anything already in the past (or too close to now).
func freeSlotsForDate(techID uint, day time.Time) []SlotRange {
	slots := []SlotRange{}
	dateStr := day.Format("2006-01-02")

	var off int64
	db.DB.Model(&models.TimeOff{}).
		Where("technician_id = ? AND date = ?", techID, dateStr).
		Count(&off)
	if off > 0 {
		return slots
	}

	var wh models.WorkingHours
	if err := db.DB.
		Where("technician_id = ? AND day_of_week = ? AND enabled = ?", techID, int(day.Weekday()), true).
		First(&wh).Error; err != nil {
		return slots
	}

	start, ok1 := hhmmToMinutes(wh.StartTime)
	end, ok2 := hhmmToMinutes(wh.EndTime)
	if !ok1 || !ok2 || wh.SlotMinutes <= 0 {
		return slots
	}

	// Existing active bookings that day (cancelled ones free the time again)
	var booked []models.Booking
	db.DB.Select("start_time", "end_time").
		Where("technician_id = ? AND booking_date = ? AND status <> ?", techID, dateStr, "cancelled").
		Find(&booked)

	type interval struct{ start, end int }
	busy := make([]interval, 0, len(booked))
	for _, b := range booked {
		bs, ok := hhmmToMinutes(b.StartTime)
		if !ok {
			continue
		}
		be, ok := hhmmToMinutes(b.EndTime)
		if !ok {
			be = bs + wh.SlotMinutes
		}
		busy = append(busy, interval{bs, be})
	}

	earliest := time.Now().In(appLocation).Add(minLeadMinutes * time.Minute)

	for m := start; m+wh.SlotMinutes <= end; m += wh.SlotMinutes {
		clash := false
		for _, b := range busy {
			if m < b.end && m+wh.SlotMinutes > b.start {
				clash = true
				break
			}
		}
		if clash {
			continue
		}
		slotStart := time.Date(day.Year(), day.Month(), day.Day(), m/60, m%60, 0, 0, appLocation)
		if slotStart.Before(earliest) {
			continue
		}
		slots = append(slots, SlotRange{Start: minutesToHHMM(m), End: minutesToHHMM(m + wh.SlotMinutes)})
	}
	return slots
}

// ── PUBLIC: GET /technicians/:id/slots?days=14 ──────────────────
// Free slots for the next N days, so the client can pick a real date.
func GetTechnicianSlots(c *gin.Context) {
	techID, err := strconv.ParseUint(c.Param("id"), 10, 64)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid technician id"})
		return
	}

	days := 14
	if q := c.Query("days"); q != "" {
		if n, err := strconv.Atoi(q); err == nil && n > 0 && n <= bookingHorizonDays {
			days = n
		}
	}

	type daySlots struct {
		Date      string      `json:"date"`
		DayOfWeek int         `json:"dayOfWeek"`
		Slots     []SlotRange `json:"slots"`
	}

	today := startOfDay(time.Now())
	out := make([]daySlots, 0, days)
	for i := 0; i < days; i++ {
		d := today.AddDate(0, 0, i)
		out = append(out, daySlots{
			Date:      d.Format("2006-01-02"),
			DayOfWeek: int(d.Weekday()),
			Slots:     freeSlotsForDate(uint(techID), d),
		})
	}

	c.JSON(http.StatusOK, gin.H{"days": out})
}

// ── TECHNICIAN: GET /schedule ───────────────────────────────────
func GetMySchedule(c *gin.Context) {
	techID, ok := scheduleUserID(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
		return
	}

	var rows []models.WorkingHours
	db.DB.Where("technician_id = ?", techID).Find(&rows)

	byDay := map[int]models.WorkingHours{}
	slotMinutes := 60
	for _, r := range rows {
		byDay[r.DayOfWeek] = r
		if r.SlotMinutes > 0 {
			slotMinutes = r.SlotMinutes
		}
	}

	days := make([]gin.H, 0, 7)
	for d := 0; d < 7; d++ {
		r, found := byDay[d]
		if !found {
			r = models.WorkingHours{DayOfWeek: d, Enabled: false, StartTime: "09:00", EndTime: "17:00"}
		}
		days = append(days, gin.H{
			"dayOfWeek": d,
			"enabled":   r.Enabled,
			"startTime": r.StartTime,
			"endTime":   r.EndTime,
		})
	}

	c.JSON(http.StatusOK, gin.H{"slotMinutes": slotMinutes, "days": days})
}

// ── TECHNICIAN: PUT /schedule ───────────────────────────────────
type scheduleDayInput struct {
	DayOfWeek int    `json:"dayOfWeek"`
	Enabled   bool   `json:"enabled"`
	StartTime string `json:"startTime"`
	EndTime   string `json:"endTime"`
}

type saveScheduleInput struct {
	SlotMinutes int                `json:"slotMinutes"`
	Days        []scheduleDayInput `json:"days"`
}

func SaveMySchedule(c *gin.Context) {
	techID, ok := scheduleUserID(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
		return
	}

	var in saveScheduleInput
	if err := c.ShouldBindJSON(&in); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid request"})
		return
	}

	if in.SlotMinutes < 15 || in.SlotMinutes > 240 || in.SlotMinutes%15 != 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Slot length must be between 15 and 240 minutes, in steps of 15"})
		return
	}
	if len(in.Days) == 0 || len(in.Days) > 7 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Send between 1 and 7 days"})
		return
	}

	seen := map[int]bool{}
	rows := make([]models.WorkingHours, 0, len(in.Days))
	for _, d := range in.Days {
		if d.DayOfWeek < 0 || d.DayOfWeek > 6 || seen[d.DayOfWeek] {
			c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid or repeated day"})
			return
		}
		seen[d.DayOfWeek] = true

		start, ok1 := hhmmToMinutes(d.StartTime)
		end, ok2 := hhmmToMinutes(d.EndTime)
		if !ok1 || !ok2 {
			c.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("%s: invalid time", scheduleDayNames[d.DayOfWeek])})
			return
		}
		if d.Enabled && end-start < in.SlotMinutes {
			c.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf(
				"%s: the working day must be at least one slot (%d min) long", scheduleDayNames[d.DayOfWeek], in.SlotMinutes)})
			return
		}

		rows = append(rows, models.WorkingHours{
			TechnicianID: techID,
			DayOfWeek:    d.DayOfWeek,
			Enabled:      d.Enabled,
			StartTime:    minutesToHHMM(start),
			EndTime:      minutesToHHMM(end),
			SlotMinutes:  in.SlotMinutes,
		})
	}

	err := db.DB.Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("technician_id = ?", techID).Delete(&models.WorkingHours{}).Error; err != nil {
			return err
		}
		return tx.Create(&rows).Error
	})
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not save schedule"})
		return
	}

	c.JSON(http.StatusOK, gin.H{"message": "Schedule saved"})
}

// ── TECHNICIAN: days off ────────────────────────────────────────
// GET /time-off  — upcoming days off
func GetMyTimeOff(c *gin.Context) {
	techID, ok := scheduleUserID(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
		return
	}

	today := startOfDay(time.Now()).Format("2006-01-02")
	var list []models.TimeOff
	db.DB.Where("technician_id = ? AND date >= ?", techID, today).Order("date ASC").Find(&list)

	c.JSON(http.StatusOK, list)
}

// POST /time-off  — body: { "date": "2026-12-24", "reason": "Holiday" }
func AddTimeOff(c *gin.Context) {
	techID, ok := scheduleUserID(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
		return
	}

	var in struct {
		Date   string `json:"date"`
		Reason string `json:"reason"`
	}
	if err := c.ShouldBindJSON(&in); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid request"})
		return
	}

	day, err := time.ParseInLocation("2006-01-02", in.Date, appLocation)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid date"})
		return
	}
	if day.Before(startOfDay(time.Now())) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "You can't add a day off in the past"})
		return
	}
	dateStr := day.Format("2006-01-02")

	var existing int64
	db.DB.Model(&models.TimeOff{}).Where("technician_id = ? AND date = ?", techID, dateStr).Count(&existing)
	if existing > 0 {
		c.JSON(http.StatusConflict, gin.H{"error": "That day is already marked as a day off"})
		return
	}

	entry := models.TimeOff{TechnicianID: techID, Date: dateStr, Reason: strings.TrimSpace(in.Reason)}
	if err := db.DB.Create(&entry).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not save day off"})
		return
	}

	// Bookings already made for that day are NOT cancelled automatically —
	// we tell the technician so they can deal with them.
	var conflicts int64
	db.DB.Model(&models.Booking{}).
		Where("technician_id = ? AND booking_date = ? AND status NOT IN ?", techID, dateStr, []string{"cancelled", "completed"}).
		Count(&conflicts)

	c.JSON(http.StatusCreated, gin.H{"timeOff": entry, "conflicts": conflicts})
}

// DELETE /time-off/:id
func DeleteTimeOff(c *gin.Context) {
	techID, ok := scheduleUserID(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
		return
	}

	res := db.DB.Where("id = ? AND technician_id = ?", c.Param("id"), techID).Delete(&models.TimeOff{})
	if res.Error != nil || res.RowsAffected == 0 {
		c.JSON(http.StatusNotFound, gin.H{"error": "Day off not found"})
		return
	}

	c.JSON(http.StatusOK, gin.H{"message": "Day off removed"})
}

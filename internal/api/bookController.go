package api

import (
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"OneFixAL/internal/db"
	"OneFixAL/internal/models"
	"OneFixAL/internal/websocket"
	"github.com/gin-gonic/gin"
)

const PlatformFeePercent = 2
const BookingFeePercent  = 10

type CreateBookingRequest struct {
	TechnicianID uint    `json:"technician_id"`
	Date         string  `json:"date"`       // "2026-12-16"
	StartTime    string  `json:"start_time"` // "10:00" — must be one of the free slots for that date
	LocationLat  float64 `json:"location_lat"`
	LocationLon  float64 `json:"location_lon"`
	Description  string  `json:"description"`
	// ✅ No job_price here — the technician sets it
}

func CreateBooking(c *gin.Context) {
	userIDVal, exists := c.Get("userID")
	if !exists {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
		return
	}
	userID := userIDVal.(uint)

	var req CreateBookingRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	// Clients and technicians can both book, but nobody can book themselves
	if userID == req.TechnicianID {
		c.JSON(http.StatusForbidden, gin.H{"error": "You cannot book your own service"})
		return
	}

	if strings.TrimSpace(req.Description) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Please describe your problem"})
		return
	}

	// The person being booked must actually be a technician
	var tech models.User
	if err := db.DB.First(&tech, req.TechnicianID).Error; err != nil || tech.Role != "technician" {
		c.JSON(http.StatusNotFound, gin.H{"error": "Technician not found"})
		return
	}

	// Date must be valid and inside the booking window
	day, err := time.ParseInLocation("2006-01-02", req.Date, appLocation)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid date"})
		return
	}
	today := startOfDay(time.Now())
	if day.Before(today) || day.After(today.AddDate(0, 0, bookingHorizonDays)) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Pick a date within the next 30 days"})
		return
	}

	// The requested time must be one of the technician's currently free slots
	var chosen *SlotRange
	for _, s := range freeSlotsForDate(req.TechnicianID, day) {
		if s.Start == req.StartTime {
			s := s
			chosen = &s
			break
		}
	}
	if chosen == nil {
		c.JSON(http.StatusConflict, gin.H{"error": "That time is no longer available. Please pick another."})
		return
	}

	startMin, _ := hhmmToMinutes(chosen.Start)
	dateStr := day.Format("2006-01-02")

	booking := models.Booking{
		CustomerID:     userID,
		TechnicianID:   req.TechnicianID,
		BookingDate:    dateStr,
		StartTime:      chosen.Start,
		EndTime:        chosen.End,
		Timeslot:       time.Date(day.Year(), day.Month(), day.Day(), startMin/60, startMin%60, 0, 0, appLocation),
		LocationLat:    req.LocationLat,
		LocationLon:    req.LocationLon,
		Description:    req.Description,
		JobPrice:       0,
		BookingFee:     0,
		PlatformFee:    0,
		TotalAmount:    0,
		PriceSetByTech: false,
		Status:         "pending",
		PaymentStatus:  "unpaid",
		CreatedAt:      time.Now(),
	}

	// A unique index on (technician, date, start time) for active bookings
	// is the last line of defence if two people book the same slot at once.
	if err := db.DB.Create(&booking).Error; err != nil {
		if isDuplicateKeyError(err) {
			c.JSON(http.StatusConflict, gin.H{"error": "Someone just booked that time. Please pick another."})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to create booking"})
		return
	}

	// Notify technician
	var customer models.User
	var technician models.User
	db.DB.First(&customer, booking.CustomerID)
	db.DB.First(&technician, booking.TechnicianID)

	websocket.SendNotification(booking.TechnicianID, fmt.Sprintf(
		"New booking request from %s for %s at %s.", customer.Name, dateStr, chosen.Start,
	))

	go sendEmail(
		technician.Email,
		"OneFixAL - New Booking Request",
		fmt.Sprintf(
			"New booking from %s!\n\nWhen: %s, %s-%s\nProblem: %s\n\nLog in to set your price and accept or decline.",
			customer.Name, dateStr, chosen.Start, chosen.End, booking.Description,
		),
	)

	c.JSON(http.StatusOK, gin.H{
		"message": "Booking sent! The technician will review and set a price.",
		"booking": booking,
	})
}

// ── NEW: Technician sets price ───────────────────────────────────
// POST /bookings/:id/set-price
// Body: { "job_price": 3000 }
func SetBookingPrice(c *gin.Context) {
	id := c.Param("id")
	userID, _ := c.Get("userID")

	var req struct {
		JobPrice int64 `json:"job_price"`
	}
	if err := c.ShouldBindJSON(&req); err != nil || req.JobPrice <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Valid job price is required"})
		return
	}

	var booking models.Booking
	if err := db.DB.First(&booking, id).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "Booking not found"})
		return
	}

	// Only the assigned technician can set price
	if booking.TechnicianID != userID.(uint) {
		c.JSON(http.StatusForbidden, gin.H{"error": "Not your booking"})
		return
	}

	if booking.Status != "pending" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Price can only be set on pending bookings"})
		return
	}

	// Calculate fees
	bookingFee  := (req.JobPrice * int64(BookingFeePercent)) / 100
	platformFee := (req.JobPrice * int64(PlatformFeePercent)) / 100

	booking.JobPrice       = req.JobPrice
	booking.BookingFee     = bookingFee
	booking.PlatformFee    = platformFee
	booking.TotalAmount    = req.JobPrice
	booking.PriceSetByTech = true
	booking.Status         = "price_set"

	if err := db.DB.Save(&booking).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to set price"})
		return
	}

	// Notify client via websocket + email
	var customer models.User
	db.DB.First(&customer, booking.CustomerID)

	websocket.SendNotification(booking.CustomerID, fmt.Sprintf(
		"Technician set a price of %d LEK for your booking. Log in to accept!", booking.JobPrice,
	))

	go sendEmail(
		customer.Email,
		"OneFixAL - Technician Set a Price for Your Booking",
		fmt.Sprintf(
			"Your technician reviewed your request and set a price!\n\n"+
				"Job Price:    %d LEK\n"+
				"Booking Fee:  %d LEK (10%% deposit due now)\n"+
				"Platform Fee: %d LEK (2%% OneFixAL)\n"+
				"Total:        %d LEK\n\n"+
				"Log in to accept or cancel.",
			booking.JobPrice, booking.BookingFee, booking.PlatformFee, booking.TotalAmount,
		),
	)

	c.JSON(http.StatusOK, gin.H{
		"message": "Price set, client has been notified",
		"booking": booking,
	})
}

// ── NEW: Client accepts price ────────────────────────────────────
// POST /bookings/:id/accept-price
func AcceptBookingPrice(c *gin.Context) {
	id := c.Param("id")
	userID, _ := c.Get("userID")

	var booking models.Booking
	if err := db.DB.First(&booking, id).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "Booking not found"})
		return
	}

	if booking.CustomerID != userID.(uint) {
		c.JSON(http.StatusForbidden, gin.H{"error": "Not your booking"})
		return
	}

	if booking.Status != "price_set" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "No price to accept yet"})
		return
	}

	booking.Status = "confirmed"
	if err := db.DB.Save(&booking).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to confirm booking"})
		return
	}

	// Notify technician
	var technician models.User
	db.DB.First(&technician, booking.TechnicianID)

	websocket.SendNotification(booking.TechnicianID, "Client accepted your price! Job is confirmed.")

	go sendEmail(
		technician.Email,
		"OneFixAL - Client Accepted Your Price!",
		fmt.Sprintf(
			"Great news! The client accepted your price of %d LEK.\n\nJob is confirmed. Please proceed with the work.",
			booking.JobPrice,
		),
	)

	c.JSON(http.StatusOK, gin.H{
		"message": "Booking confirmed!",
		"booking": booking,
	})
}

func DeleteBooking(c *gin.Context) {
    id := c.Param("id")
    userID, _ := c.Get("userID")

    var booking models.Booking
    if err := db.DB.First(&booking, id).Error; err != nil {
        c.JSON(http.StatusNotFound, gin.H{"error": "Booking not found"})
        return
    }

    // Only owner can delete
    uid := userID.(uint)
    if booking.CustomerID != uid && booking.TechnicianID != uid {
        c.JSON(http.StatusForbidden, gin.H{"error": "Not your booking"})
        return
    }

    // Only allow delete on completed or cancelled
    if booking.Status != "completed" && booking.Status != "cancelled" {
        c.JSON(http.StatusBadRequest, gin.H{"error": "Can only remove completed or cancelled bookings"})
        return
    }

    if err := db.DB.Delete(&booking).Error; err != nil {
        c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to delete booking"})
        return
    }

    c.JSON(http.StatusOK, gin.H{"message": "Booking removed"})
}

// ── Email helper ─────────────────────────────────────────────────
func sendEmail(toEmail, subject, body string) {
	if toEmail == "" {
		return
	}
	apiKey    := os.Getenv("SENDGRID_API_KEY")
	fromEmail := os.Getenv("SMTP_USER")

	payload := fmt.Sprintf(`{
		"personalizations": [{"to": [{"email": "%s"}]}],
		"from": {"email": "%s", "name": "OneFixAL"},
		"subject": "%s",
		"content": [{"type": "text/plain", "value": %q}]
	}`, toEmail, fromEmail, subject, body)

	req, err := http.NewRequest("POST", "https://api.sendgrid.com/v3/mail/send", strings.NewReader(payload))
	if err != nil {
		fmt.Println("❌ Email build error:", err)
		return
	}
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Content-Type", "application/json")

	client := &http.Client{}
	resp, err := client.Do(req)
	if err != nil {
		fmt.Println("❌ Email send error:", err)
		return
	}
	defer resp.Body.Close()
	fmt.Printf("📨 Email to %s — status: %d\n", toEmail, resp.StatusCode)
}

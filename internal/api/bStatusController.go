// booking status Controller
package api

import (
	"net/http"

	"OneFixAL/internal/db"
	"OneFixAL/internal/models"
	"OneFixAL/internal/websocket"

	"github.com/gin-gonic/gin"
)

type UpdateBookingStatusInput struct {
	Status string `json:"status"` // confirmed, cancelled

}

func UpdateBookingStatus(c *gin.Context) {
	id := c.Param("id") // booking ID

	userIDVal, exists := c.Get("userID")
	if !exists {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
		return
	}
	uid, ok := userIDVal.(uint)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Invalid user ID"})
		return
	}

	var input UpdateBookingStatusInput
	if err := c.ShouldBindJSON(&input); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid input"})
		return
	}

	var booking models.Booking
	if err := db.DB.First(&booking, id).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "Booking not found"})
		return
	}

	// Only the two people on this booking can change it.
	// Who is "customer" and who is "technician" is decided per booking,
	// not by account role (a technician can also be a customer elsewhere).
	isCustomer := booking.CustomerID == uid
	isTechnician := booking.TechnicianID == uid
	if !isCustomer && !isTechnician {
		c.JSON(http.StatusForbidden, gin.H{"error": "Not your booking"})
		return
	}

	if booking.Status == "completed" || booking.Status == "cancelled" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "This booking is already closed"})
		return
	}

	switch input.Status {
	case "cancelled":
		// either side may cancel
	case "in_progress":
		if !isTechnician || booking.Status != "confirmed" {
			c.JSON(http.StatusForbidden, gin.H{"error": "Only the technician can start a confirmed job"})
			return
		}
	case "completed":
		if !isTechnician || booking.Status != "in_progress" {
			c.JSON(http.StatusForbidden, gin.H{"error": "Only the technician can complete a job in progress"})
			return
		}
	default:
		// "confirmed" is only reachable through POST /bookings/:id/accept-price
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid status"})
		return
	}

	booking.Status = input.Status
	if err := db.DB.Save(&booking).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to update booking"})
		return
	}

	// Cancelling frees the time automatically (slots are computed from active bookings).
	// Only old-style bookings still hold a legacy slot that needs releasing.
	if input.Status == "cancelled" && booking.AvailabilityID != nil {
		db.DB.Model(&models.Availability{}).
			Where("id = ?", *booking.AvailabilityID).
			Update("is_booked", false)
	}

	// Notify the other person on the booking
	other := booking.CustomerID
	if isCustomer {
		other = booking.TechnicianID
	}
	switch input.Status {
	case "cancelled":
		websocket.SendNotification(other, "A booking was cancelled.")
	case "in_progress":
		websocket.SendNotification(other, "Your technician has started the job.")
	case "completed":
		websocket.SendNotification(other, "Your job has been marked as completed.")
	}

	c.JSON(http.StatusOK, gin.H{
		"message": "Booking status updated",
		"booking": booking,
	})
}

func GetMyBookings(c *gin.Context) {
	userID, _ := c.Get("userID")

	// Everything the user is part of: bookings they made as a customer
	// AND jobs booked with them as a technician.
	var bookings []models.Booking
	if err := db.DB.
		Where("customer_id = ? OR technician_id = ?", userID, userID).
		Order("created_at DESC").
		Find(&bookings).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to load bookings"})
		return
	}

	c.JSON(http.StatusOK, bookings)
}

func GetTechnicianBookings(c *gin.Context) {
	technicianID := c.GetInt("userID")

	var bookings []models.Booking

	err := db.DB.
		Preload("Customer").
		Preload("Availability").
		Where("technician_id = ?", technicianID).
		Find(&bookings).Error

	if err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}

	c.JSON(200, bookings)
}

// Notifications- -- - -- -

func GetNotifications(c *gin.Context) {
	userID := c.GetInt("userID")

	var notifs []models.Notification
	db.DB.Where("user_id = ? AND seen = ?", userID, false).Find(&notifs)

	c.JSON(200, notifs)
}

func MarkNotificationSeen(c *gin.Context) {
	id := c.Param("id")
	db.DB.Model(&models.Notification{}).Where("id = ?", id).Update("seen", true)
	c.JSON(200, gin.H{"message": "Notification marked as seen"})
}

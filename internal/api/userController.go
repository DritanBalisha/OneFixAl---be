package api

import (
	"OneFixAL/internal/db"
	"OneFixAL/internal/models"
	"crypto/rand"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"golang.org/x/crypto/bcrypt"
)

func getJWTSecret() []byte {
	secret := os.Getenv("JWT_SECRET")
	if secret == "" {
		return []byte("your_secret_key")
	}
	return []byte(secret)
}

func HashPassword(password string) (string, error) {
	bytes, err := bcrypt.GenerateFromPassword([]byte(password), 14)
	return string(bytes), err
}

func CheckPasswordHash(password, hash string) bool {
	err := bcrypt.CompareHashAndPassword([]byte(hash), []byte(password))
	return err == nil
}

// GenerateJWT — 7-day expiry so users stay logged in for a week
func GenerateJWT(userID uint, role string) (string, error) {
	claims := jwt.MapClaims{
		"sub":  userID,
		"role": role,
		"exp":  time.Now().Add(time.Hour * 24 * 7).Unix(), // ← 7 days
		"iat":  time.Now().Unix(),
	}
	token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	return token.SignedString(getJWTSecret())
}

func GetUserByID(c *gin.Context) {
	id := c.Param("id")
	var user models.User
	if err := db.DB.First(&user, id).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "User not found"})
		return
	}
	c.JSON(http.StatusOK, user)
}

func GetProfile(c *gin.Context) {
	userID, exists := c.Get("userID")
	if !exists {
		c.JSON(401, gin.H{"error": "User ID not found in token"})
		return
	}
	var user models.User
	if err := db.DB.First(&user, userID).Error; err != nil {
		c.JSON(404, gin.H{"error": "User not found"})
		return
	}
	response := gin.H{
		"id":    user.ID,
		"name":  user.Name,
		"email": user.Email,
		"phone": user.Phone,
		"role":  user.Role,
	}
	if user.Role == "technician" {
		var techProfile models.TechnicianProfile
		if err := db.DB.Where("user_id = ?", user.ID).First(&techProfile).Error; err == nil {
			response["technicianProfile"] = techProfile
		}
	}
	c.JSON(200, response)
}

func GetTechniciansHandler(c *gin.Context) {
	var users []models.User
	if err := db.DB.Preload("TechnicianProfile").Where("role = ?", "technician").Find(&users).Error; err != nil {
		c.JSON(500, gin.H{"error": "Failed to fetch technicians"})
		return
	}
	c.JSON(200, users)
}

func Signup(c *gin.Context) {
	var input struct {
		Name     string `json:"name"`
		Email    string `json:"email"`
		Phone    string `json:"phone"`
		Password string `json:"password"`
	}
	if err := c.ShouldBindJSON(&input); err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	hashedPassword, _ := HashPassword(input.Password)
	user := models.User{
		Name:     input.Name,
		Email:    input.Email,
		Phone:    input.Phone,
		Password: hashedPassword,
	}
	if err := db.DB.Create(&user).Error; err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	c.JSON(200, gin.H{"message": "User created successfully"})
}

func Login(c *gin.Context) {
	var input struct {
		Email    string `json:"email"`
		Password string `json:"password"`
	}
	if err := c.ShouldBindJSON(&input); err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	var user models.User
	if err := db.DB.Where("email = ?", input.Email).First(&user).Error; err != nil {
		c.JSON(401, gin.H{"error": "Invalid email or password"})
		return
	}
	if !CheckPasswordHash(input.Password, user.Password) {
		c.JSON(401, gin.H{"error": "Invalid email or password"})
		return
	}
	token, _ := GenerateJWT(user.ID, user.Role)
	c.JSON(200, gin.H{
		"token": token,
		"user": gin.H{
			"id":    user.ID,
			"name":  user.Name,
			"email": user.Email,
			"phone": user.Phone,
			"role":  user.Role,
		},
	})
}

// ── DELETE ACCOUNT ───────────────────────────────────────────────────────────
// DELETE /auth/delete-account
// Requires: Authorization: Bearer <token>
// Body: { "password": "current_password" }  ← confirms intent
func DeleteAccount(c *gin.Context) {
	userIDVal, exists := c.Get("userID")
	if !exists {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
		return
	}

	var userID uint
	switch v := userIDVal.(type) {
	case uint:
		userID = v
	case float64:
		userID = uint(v)
	default:
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Invalid user ID"})
		return
	}

	// Require password confirmation so a stolen token can't delete the account
	var input struct {
		Password string `json:"password"`
	}
	if err := c.ShouldBindJSON(&input); err != nil || input.Password == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Password is required to delete your account"})
		return
	}

	var user models.User
	if err := db.DB.First(&user, userID).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "User not found"})
		return
	}

	if !CheckPasswordHash(input.Password, user.Password) {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Incorrect password"})
		return
	}

	// Delete related data first to avoid FK constraint errors
	// Adjust table names to match your actual models
	db.DB.Where("user_id = ?", userID).Delete(&models.TechnicianProfile{})
	db.DB.Where("user_id = ?", userID).Delete(&models.OTPCode{})
	db.DB.Where("technician_id = ?", userID).Delete(&models.WorkingHours{})
	db.DB.Where("technician_id = ?", userID).Delete(&models.TimeOff{})
	// Cancel any active bookings this user owns (as client or technician)
	db.DB.Model(&models.Booking{}).
		Where("(customer_id = ? OR technician_id = ?) AND status NOT IN (?)",
			userID, userID, []string{"completed", "cancelled"}).
		Update("status", "cancelled")

	// Hard delete the user
	if err := db.DB.Unscoped().Delete(&user).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not delete account"})
		return
	}

	fmt.Printf("🗑️  Account deleted: user %d (%s)\n", userID, user.Email)
	c.JSON(http.StatusOK, gin.H{"message": "Account deleted successfully"})
}

func SetRole(c *gin.Context) {
	userID, _ := c.Get("userID")
	var body struct {
		Role string `json:"role"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid request"})
		return
	}
	if body.Role != "client" && body.Role != "technician" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid role"})
		return
	}
	var user models.User
	if err := db.DB.First(&user, userID).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "User not found"})
		return
	}
	user.Role = body.Role
	if err := db.DB.Save(&user).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not update role"})
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"id":    user.ID,
		"name":  user.Name,
		"email": user.Email,
		"phone": user.Phone,
		"role":  user.Role,
	})
}

func CreateOrUpdateTechnicianProfile(c *gin.Context) {
	userIDVal, exists := c.Get("userID")
	if !exists {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
		return
	}
	var userID uint
	switch v := userIDVal.(type) {
	case uint:
		userID = v
	case float64:
		userID = uint(v)
	default:
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Invalid user ID type"})
		return
	}
	var input models.TechnicianProfile
	if err := c.ShouldBindJSON(&input); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	input.UserID = userID
	var profile models.TechnicianProfile
	if err := db.DB.Where("user_id = ?", userID).First(&profile).Error; err == nil {
		if err := db.DB.Model(&profile).Updates(input).Error; err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to update profile"})
			return
		}
	} else {
		if err := db.DB.Create(&input).Error; err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		profile = input
	}
	c.JSON(http.StatusOK, gin.H{"profile": profile})
}

func GetTechnicianProfile(c *gin.Context) {
	userIDVal, exists := c.Get("userID")
	if !exists {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
		return
	}
	var userID uint
	switch v := userIDVal.(type) {
	case uint:
		userID = v
	case float64:
		userID = uint(v)
	default:
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Invalid user ID type"})
		return
	}
	var profile models.TechnicianProfile
	if err := db.DB.Where("user_id = ?", userID).First(&profile).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "Profile not found"})
		return
	}
	c.JSON(http.StatusOK, profile)
}

// ── OTP HELPERS ──────────────────────────────────────────────────────────────

func generateOTP() (string, error) {
	const digits = "0123456789"
	otp := make([]byte, 6)
	for i := range otp {
		num, err := rand.Int(rand.Reader, big.NewInt(int64(len(digits))))
		if err != nil {
			return "", err
		}
		otp[i] = digits[num.Int64()]
	}
	return string(otp), nil
}

func sendOTPEmail(toEmail, otpCode string) error {
	apiKey    := os.Getenv("SENDGRID_API_KEY")
	fromEmail := os.Getenv("SMTP_USER")

	fmt.Printf("📧 Sending to: %s from: %s apiKey set: %v\n", toEmail, fromEmail, apiKey != "")

	body := fmt.Sprintf(`{
		"personalizations": [{"to": [{"email": "%s"}]}],
		"from": {"email": "%s", "name": "OneFixAL"},
		"subject": "OneFixAL - Password Reset Code",
		"content": [{
			"type": "text/plain",
			"value": "Your OneFixAL password reset code is:\n\n  %s\n\nThis code expires in 10 minutes.\nIf you did not request this, ignore this email."
		}]
	}`, toEmail, fromEmail, otpCode)

	req, err := http.NewRequest("POST", "https://api.sendgrid.com/v3/mail/send", strings.NewReader(body))
	if err != nil {
		return fmt.Errorf("request build error: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Content-Type", "application/json")

	resp, err := (&http.Client{}).Do(req)
	if err != nil {
		return fmt.Errorf("sendgrid request error: %v", err)
	}
	defer resp.Body.Close()

	respBody, _ := io.ReadAll(resp.Body)
	fmt.Printf("📨 SendGrid status: %d, body: %s\n", resp.StatusCode, string(respBody))

	if resp.StatusCode >= 400 {
		return fmt.Errorf("SendGrid error: status %d — %s", resp.StatusCode, string(respBody))
	}
	return nil
}

// ── OTP HANDLERS ─────────────────────────────────────────────────────────────

func ForgotPassword(c *gin.Context) {
	var input struct {
		Email string `json:"email"`
	}
	if err := c.ShouldBindJSON(&input); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Email is required"})
		return
	}
	input.Email = strings.TrimSpace(strings.ToLower(input.Email))
	if input.Email == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Email is required"})
		return
	}

	var user models.User
	if err := db.DB.Where("email = ?", input.Email).First(&user).Error; err != nil {
		// Don't reveal whether the email exists
		c.JSON(http.StatusOK, gin.H{"message": "If that email exists, a reset code has been sent"})
		return
	}

	// Invalidate old OTPs
	db.DB.Model(&models.OTPCode{}).
		Where("user_id = ? AND purpose = ? AND used = ?", user.ID, "reset_password", false).
		Update("used", true)

	otp, err := generateOTP()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not generate reset code"})
		return
	}

	hashedOTP, err := HashPassword(otp)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not process reset code"})
		return
	}

	otpRecord := models.OTPCode{
		UserID:    user.ID,
		Code:      hashedOTP,
		Purpose:   "reset_password",
		ExpiresAt: time.Now().Add(10 * time.Minute),
		Used:      false,
	}
	if err := db.DB.Create(&otpRecord).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not save reset code"})
		return
	}

	if err := sendOTPEmail(user.Email, otp); err != nil {
		db.DB.Delete(&otpRecord)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not send email, try again later"})
		return
	}

	c.JSON(http.StatusOK, gin.H{"message": "If that email exists, a reset code has been sent"})
}

func VerifyOTPAndResetPassword(c *gin.Context) {
	var input struct {
		Email       string `json:"email"`
		OTP         string `json:"otp"`
		NewPassword string `json:"new_password"`
	}
	if err := c.ShouldBindJSON(&input); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid request body"})
		return
	}
	if input.Email == "" || input.OTP == "" || input.NewPassword == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Email, OTP and new password are required"})
		return
	}
	if len(input.NewPassword) < 6 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Password must be at least 6 characters"})
		return
	}

	var user models.User
	if err := db.DB.Where("email = ?", input.Email).First(&user).Error; err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid code or email"})
		return
	}

	var otpRecord models.OTPCode
	if err := db.DB.Where(
		"user_id = ? AND purpose = ? AND used = ?", user.ID, "reset_password", false,
	).Order("created_at DESC").First(&otpRecord).Error; err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "No active reset code found, please request a new one"})
		return
	}

	if time.Now().After(otpRecord.ExpiresAt) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Reset code has expired, please request a new one"})
		return
	}
	if !CheckPasswordHash(input.OTP, otpRecord.Code) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid reset code"})
		return
	}

	newHashed, err := HashPassword(input.NewPassword)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not process new password"})
		return
	}
	if err := db.DB.Model(&user).Update("password", newHashed).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not update password"})
		return
	}

	db.DB.Model(&otpRecord).Update("used", true)
	fmt.Printf("✅ Password reset for %s\n", user.Email)
	c.JSON(http.StatusOK, gin.H{"message": "Password reset successfully, you can now log in"})
}

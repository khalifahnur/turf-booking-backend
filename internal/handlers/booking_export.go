package handlers

import (
	"bytes"
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"turf-booking-backend/internal/middleware"
	"turf-booking-backend/internal/models"
	"turf-booking-backend/internal/schedule"
)

// bookingsCSVHeader names the columns of the reconciliation export, in order.
var bookingsCSVHeader = []string{
	"Session date", "Session time", "Pitch", "Name", "Phone",
	"Booking status", "Payment status",
	"Amount paid (KSh)", "List price (KSh)", "Discount",
	"Payment reference", "Booked at (Nairobi time)",
}

// ExportBookingsAdmin sends the bookings of a range of session dates as a CSV file,
// for matching against the Paystack and M-Pesa statements. It must be wrapped in
// AdminOnly: it carries names, phone numbers and payment references.
//
// Query: from and to (YYYY-MM-DD, either may be left out) bound the session date,
// both ends included; paid=1 leaves out bookings still waiting for their payment.
func (h *BookingHandler) ExportBookingsAdmin(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	from, to := q.Get("from"), q.Get("to")
	for _, d := range []string{from, to} {
		if d == "" {
			continue
		}
		if parsed, err := time.Parse("2006-01-02", d); err != nil || parsed.Format("2006-01-02") != d {
			middleware.UserError(w, "Dates must be written as YYYY-MM-DD.", http.StatusBadRequest)
			return
		}
	}
	if from != "" && to != "" && from > to {
		middleware.UserError(w, "The start date must not be after the end date.", http.StatusBadRequest)
		return
	}
	paidOnly := q.Get("paid") == "1"

	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()

	bookings, err := h.store.ExportBookings(ctx, from, to, paidOnly)
	if errors.Is(err, errTooManyBookings) {
		middleware.UserError(w, fmt.Sprintf("That range has more than %d bookings. Choose a shorter one.", maxExportBookings), http.StatusRequestEntityTooLarge)
		return
	}
	if err != nil {
		log.Printf("[DB_ERROR] export bookings: %v", err)
		http.Error(w, "Failed to export the bookings", http.StatusInternalServerError)
		return
	}
	body, err := buildBookingsCSV(bookings)
	if err != nil {
		log.Printf("[ERROR] export bookings csv: %v", err)
		http.Error(w, "Failed to export the bookings", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="`+exportFilename(from, to, paidOnly)+`"`)
	w.Header().Set("X-Row-Count", strconv.Itoa(len(bookings)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

// exportFilename names the file after what it holds. The dates were validated, so
// nothing here can break out of the header.
func exportFilename(from, to string, paidOnly bool) string {
	name := "bookings-all"
	switch {
	case from != "" && to != "":
		name = "bookings-" + from + "_to_" + to
	case from != "":
		name = "bookings-from-" + from
	case to != "":
		name = "bookings-until-" + to
	}
	if paidOnly {
		name += "-paid"
	}
	return name + ".csv"
}

// buildBookingsCSV writes the bookings as CSV that opens correctly in Excel and
// Google Sheets: a byte order mark so accented names survive, and cells that a
// spreadsheet could take for a formula are made plain text.
func buildBookingsCSV(bookings []models.Booking) ([]byte, error) {
	var buf bytes.Buffer
	buf.WriteString("\xEF\xBB\xBF")
	w := csv.NewWriter(&buf)
	if err := w.Write(bookingsCSVHeader); err != nil {
		return nil, err
	}
	for _, b := range bookings {
		if err := w.Write(bookingCSVRow(b)); err != nil {
			return nil, err
		}
	}
	w.Flush()
	if err := w.Error(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func bookingCSVRow(b models.Booking) []string {
	return []string{
		b.BookingDetails.Date,
		b.BookingDetails.Time,
		pitchLabel(b.BookingDetails.PitchType),
		plainCell(b.Team.FullName),
		phoneCell(b.Team.PhoneNumber),
		b.BookingDetails.BookingStatus,
		b.Transaction.PaymentStatus,
		moneyCell(b.Transaction.Amount),
		moneyCell(b.Transaction.ListAmount),
		b.Transaction.Discount,
		plainCell(b.Transaction.Reference),
		bookedAtCell(b.BookingDetails.CreatedAt),
	}
}

func pitchLabel(pitchType string) string {
	switch pitchType {
	case schedule.Pitch5Aside:
		return "5-a-side"
	case schedule.Pitch8Aside:
		return "8-a-side"
	}
	return pitchType
}

// moneyCell writes whole shillings, or nothing for a booking from before prices
// were recorded (a 0 there would read as "paid nothing").
func moneyCell(amount int) string {
	if amount <= 0 {
		return ""
	}
	return strconv.Itoa(amount)
}

// phoneCell writes 254712345678 as "+254 712 345 678". The spaces matter: a bare
// 12-digit number is shown by Excel as 2.54713E+11.
func phoneCell(phone string) string {
	if len(phone) == 12 && strings.HasPrefix(phone, "254") {
		return "+254 " + phone[3:6] + " " + phone[6:9] + " " + phone[9:]
	}
	return plainCell(phone)
}

func bookedAtCell(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.In(schedule.Location()).Format("2006-01-02 15:04:05")
}

// plainCell stops a spreadsheet running a cell as a formula. A cell that starts
// with = + - @ (or a tab or return) is, in Excel and Sheets, a formula, so a name
// typed as "-2+3" or "@SUM(...)" is prefixed with an apostrophe.
func plainCell(s string) string {
	if s != "" && strings.ContainsRune("=+-@\t\r", rune(s[0])) {
		return "'" + s
	}
	return s
}

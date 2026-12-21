package handlers

import (
	"encoding/csv"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/bson/primitive"

	"turf-booking-backend/internal/models"
	"turf-booking-backend/internal/schedule"
)

// seedExport puts one booking straight into the store.
func (f *flow) seedExport(b models.Booking) {
	f.bookings.mu.Lock()
	defer f.bookings.mu.Unlock()
	b.ID = primitive.NewObjectID()
	f.bookings.rows = append(f.bookings.rows, b)
}

func exportBooking(date, name, ref, bookingStatus, paymentStatus string) models.Booking {
	return models.Booking{
		Team: models.Team{FullName: name, PhoneNumber: "254712345678"},
		BookingDetails: models.BookingDetails{
			Date: date, Time: "21:00 – 23:00", PitchType: schedule.Pitch8Aside,
			BookingStatus: bookingStatus,
			CreatedAt:     time.Date(2026, 11, 1, 19, 30, 5, 0, time.UTC), // 22:30:05 in Nairobi
		},
		Transaction: models.Transaction{PaymentStatus: paymentStatus, Reference: ref, Amount: 4000},
	}
}

func (f *flow) export(query string) *httptest.ResponseRecorder {
	return f.admin(http.MethodGet, "/api/v1/admin/bookings/export"+query, nil)
}

func readCSV(t *testing.T, rec *httptest.ResponseRecorder) [][]string {
	t.Helper()
	body := strings.TrimPrefix(rec.Body.String(), "\xEF\xBB\xBF")
	rows, err := csv.NewReader(strings.NewReader(body)).ReadAll()
	if err != nil {
		t.Fatalf("the export is not valid CSV: %v\n%s", err, rec.Body.String())
	}
	return rows
}

func TestExportCSVContent(t *testing.T) {
	f := newFlow()
	b := exportBooking(nov(3), "Wanjiru Njoroge", "ref-1", statusBooked, "Completed")
	b.Transaction.ListAmount = 5000
	b.Transaction.Discount = models.DiscountMember
	f.seedExport(b)

	rec := f.export("")
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	if !strings.HasPrefix(rec.Body.String(), "\xEF\xBB\xBF") {
		t.Error("the file must start with a byte order mark so Excel reads it as UTF-8")
	}
	if got := rec.Header().Get("Content-Type"); got != "text/csv; charset=utf-8" {
		t.Errorf("Content-Type %q", got)
	}
	if got := rec.Header().Get("Content-Disposition"); got != `attachment; filename="bookings-all.csv"` {
		t.Errorf("Content-Disposition %q", got)
	}
	if got := rec.Header().Get("X-Row-Count"); got != "1" {
		t.Errorf("X-Row-Count %q", got)
	}
	rows := readCSV(t, rec)
	if len(rows) != 2 {
		t.Fatalf("%d rows, want header + 1: %v", len(rows), rows)
	}
	if strings.Join(rows[0], "|") != strings.Join(bookingsCSVHeader, "|") {
		t.Errorf("header %v", rows[0])
	}
	want := []string{nov(3), "21:00 – 23:00", "8-a-side", "Wanjiru Njoroge", "+254 712 345 678",
		"Booked", "Completed", "4000", "5000", "member", "ref-1", "2026-11-01 22:30:05"}
	if strings.Join(rows[1], "|") != strings.Join(want, "|") {
		t.Errorf("row\n got %v\nwant %v", rows[1], want)
	}
}

func TestExportCSVCellsAreSafe(t *testing.T) {
	f := newFlow()
	a := exportBooking(nov(3), `Njoroge, "Wanjiru"`, "ref-a", statusBooked, "Completed")
	b := exportBooking(nov(4), "=HYPERLINK(\"http://evil\")", "ref-b", statusBooked, "Completed")
	c := exportBooking(nov(5), "@SUM(A1)", "ref-c", statusBooked, "Completed")
	c.Team.PhoneNumber = "0712345678" // an old row with another shape
	d := exportBooking(nov(6), "Legacy", "ref-d", statusConfirmed, "")
	d.Transaction.Amount = 0 // saved before prices were recorded
	for _, x := range []models.Booking{a, b, c, d} {
		f.seedExport(x)
	}
	rows := readCSV(t, f.export(""))
	if len(rows) != 5 {
		t.Fatalf("%d rows: %v", len(rows), rows)
	}
	if rows[1][3] != `Njoroge, "Wanjiru"` {
		t.Errorf("a name with a comma and quotes came back as %q", rows[1][3])
	}
	if !strings.HasPrefix(rows[2][3], "'=") {
		t.Errorf("a formula in a name was not neutralised: %q", rows[2][3])
	}
	if rows[3][3] != "'@SUM(A1)" {
		t.Errorf("name %q", rows[3][3])
	}
	if rows[3][4] != "0712345678" {
		t.Errorf("an unexpected phone shape must be kept as it is, got %q", rows[3][4])
	}
	if rows[4][7] != "" {
		t.Errorf("a booking without a recorded price must have a blank amount, got %q", rows[4][7])
	}
}

func TestExportFilters(t *testing.T) {
	f := newFlow()
	f.seedExport(exportBooking(nov(2), "Before", "r-before", statusBooked, "Completed"))
	f.seedExport(exportBooking(nov(3), "First day", "r-first", statusBooked, "Completed"))
	f.seedExport(exportBooking(nov(5), "Waiting", "r-waiting", statusPending, "Pending"))
	f.seedExport(exportBooking(nov(5), "Failed", "r-failed", "Failed", "Failed"))
	f.seedExport(exportBooking(nov(7), "Last day", "r-last", statusConfirmed, "Completed"))
	f.seedExport(exportBooking(nov(8), "After", "r-after", statusBooked, "Completed"))

	refs := func(query string) string {
		rec := f.export(query)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s = %d %s", query, rec.Code, rec.Body.String())
		}
		var out []string
		for _, row := range readCSV(t, rec)[1:] {
			out = append(out, row[10])
		}
		return strings.Join(out, ",")
	}
	cases := []struct{ query, want string }{
		{"?from=" + nov(3) + "&to=" + nov(7), "r-first,r-waiting,r-last"},
		{"?from=" + nov(3) + "&to=" + nov(7) + "&paid=1", "r-first,r-last"},
		{"?to=" + nov(3), "r-before,r-first"},
		{"?from=" + nov(7), "r-last,r-after"},
		{"?paid=1", "r-before,r-first,r-last,r-after"},
		{"?from=" + nov(4) + "&to=" + nov(4), ""},
	}
	for _, c := range cases {
		if got := refs(c.query); got != c.want {
			t.Errorf("%s -> %q, want %q", c.query, got, c.want)
		}
	}
	if got := f.export("?from=" + nov(3) + "&to=" + nov(7) + "&paid=1").Header().Get("Content-Disposition"); !strings.Contains(got, "bookings-2026-11-03_to_2026-11-07-paid.csv") {
		t.Errorf("Content-Disposition %q", got)
	}
}

func TestExportRejectsBadInput(t *testing.T) {
	f := newFlow()
	for _, q := range []string{"?from=yesterday", "?to=2026-13-01", "?from=2026-11-3", "?from=2026-11-07&to=2026-11-03", "?from=2026-02-30"} {
		rec := f.export(q)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s = %d, want 400", q, rec.Code)
		}
		if rec.Header().Get("X-User-Message") != "1" {
			t.Errorf("%s: the message is not marked for the admin", q)
		}
	}
}

func TestExportNeedsTheAdminKey(t *testing.T) {
	f := newFlow()
	f.seedExport(exportBooking(nov(3), "Private Person", "r1", statusBooked, "Completed"))
	for name, auth := range map[string]string{"no key": "", "wrong key": "Bearer " + strings.Repeat("x", 32), "not a bearer token": testAdminKey} {
		r := httptest.NewRequest(http.MethodGet, "/api/v1/admin/bookings/export", nil)
		if auth != "" {
			r.Header.Set("Authorization", auth)
		}
		rec := httptest.NewRecorder()
		f.adminMux().ServeHTTP(rec, r)
		if rec.Code != http.StatusUnauthorized && rec.Code != http.StatusForbidden {
			t.Errorf("%s: status %d", name, rec.Code)
		}
		if strings.Contains(rec.Body.String(), "Private Person") {
			t.Errorf("%s: the response leaked a booking", name)
		}
	}
}

func TestExportFailures(t *testing.T) {
	f := newFlow()
	f.bookings.failures = map[string]error{"ExportBookings": errors.New("mongo: secret connection detail")}
	rec := f.export("")
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status %d", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "secret") {
		t.Errorf("the database error reached the client: %q", rec.Body.String())
	}

	f.bookings.failures = map[string]error{"ExportBookings": errTooManyBookings}
	rec = f.export("")
	if rec.Code != http.StatusRequestEntityTooLarge || rec.Header().Get("X-User-Message") != "1" {
		t.Errorf("too many: status %d, user message %q", rec.Code, rec.Header().Get("X-User-Message"))
	}
}

func TestExportQueriesUseRealFieldNames(t *testing.T) {
	paths := bookingFieldPaths()
	queries := map[string]any{
		"bookingExportFilter(range)":   bookingExportFilter("2026-11-01", "2026-11-30", false),
		"bookingExportFilter(paid)":    bookingExportFilter("", "", true),
		"bookingExportFilter(from)":    bookingExportFilter("2026-11-01", "", false),
		"bookingListClauses(everyone)": bookingListClauses(false),
	}
	for name, q := range queries {
		var refs []string
		fieldRefs(q, &refs)
		if len(refs) == 0 {
			t.Errorf("%s mentions no fields; the walker is broken", name)
		}
		for _, ref := range refs {
			if ref == legacyPaymentStatusField {
				continue // old rows only; the model no longer has the field
			}
			if !paths[ref] {
				t.Errorf("%s uses field %q, which is not a bson field of Booking", name, ref)
			}
		}
	}
	if got := dayAfter("2026-11-30"); got != "2026-12-01" {
		t.Errorf("dayAfter = %q", got)
	}
}

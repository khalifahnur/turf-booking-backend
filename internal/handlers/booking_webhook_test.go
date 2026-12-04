package handlers

import (
	"crypto/hmac"
	"crypto/sha512"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"turf-booking-backend/internal/config"
	"turf-booking-backend/internal/models"
)

const webhookKey = "sk_test_booking_webhook"

// bookingHooks watches what a pitch-booking payment webhook does outside the
// database: who is told how it went, and which texts are sent.
type bookingHooks struct {
	mu       sync.Mutex
	notified []string
	texts    chan string
}

func (f *flow) watchBookingPayments() *bookingHooks {
	hooks := &bookingHooks{texts: make(chan string, 8)}
	f.h.Config.PaystackSK = webhookKey
	f.h.notify = func(ref, status string) {
		hooks.mu.Lock()
		hooks.notified = append(hooks.notified, ref+" "+status)
		hooks.mu.Unlock()
	}
	f.h.confirmSMS = func(_ *config.Config, phone, name, _, _ string) error {
		hooks.texts <- phone + " " + name
		return nil
	}
	return hooks
}

func (b *bookingHooks) told() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.notified...)
}

// webhook sends Paystack's signed webhook for a reference.
func (f *flow) webhook(event, reference, status, currency string, cents int64) *httptest.ResponseRecorder {
	raw, _ := json.Marshal(map[string]any{"event": event, "data": map[string]any{
		"reference": reference, "status": status, "currency": currency, "amount": cents,
	}})
	mac := hmac.New(sha512.New, []byte(webhookKey))
	mac.Write(raw)
	r := httptest.NewRequest(http.MethodPost, "/api/v1/webhook/paystack", strings.NewReader(string(raw)))
	r.Header.Set("x-paystack-signature", hex.EncodeToString(mac.Sum(nil)))
	rec := httptest.NewRecorder()
	f.h.PaystackWebhook(rec, r)
	return rec
}

func (f *flow) bookingStatus(reference string) (booking, payment string) {
	for _, b := range f.bookings.all() {
		if b.Transaction.Reference == reference {
			return b.BookingDetails.BookingStatus, b.Transaction.PaymentStatus
		}
	}
	return "", ""
}

func TestAPaidBookingIsSettledTextedAndAnnounced(t *testing.T) {
	f := newFlow()
	hooks := f.watchBookingPayments()
	resp := f.book(t, body{"phoneNumber": plainPhone}) // an 8-a-side 2 hour session: Ksh 10,000
	f.h.cache.body = []byte("[]")                      // a calendar somebody has just loaded

	if rec := f.webhook("charge.success", resp.Reference, "success", "KES", 1_000_000); rec.Code != http.StatusOK {
		t.Fatalf("webhook = %d", rec.Code)
	}
	if booking, payment := f.bookingStatus(resp.Reference); booking != "Booked" || payment != "Completed" {
		t.Errorf("booking = %s / %s, want Booked / Completed", booking, payment)
	}
	if f.h.cache.body != nil {
		t.Error("the public calendar must be refreshed so the booking shows at once")
	}
	if got := hooks.told(); !reflect.DeepEqual(got, []string{resp.Reference + " Completed"}) {
		t.Errorf("the payment page was told %v", got)
	}
	select {
	case sent := <-hooks.texts:
		if sent != plainPhone+" Wanjiru Njoroge" {
			t.Errorf("text to %q", sent)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no confirmation text was sent")
	}

	// Paystack repeats webhooks. The repeat changes nothing and texts nobody again.
	if rec := f.webhook("charge.success", resp.Reference, "success", "KES", 1_000_000); rec.Code != http.StatusOK {
		t.Errorf("repeat webhook = %d", rec.Code)
	}
	select {
	case <-hooks.texts:
		t.Error("a repeated webhook sent a second text")
	case <-time.After(100 * time.Millisecond):
	}
	if got := hooks.told(); len(got) != 1 {
		t.Errorf("a repeated webhook told the page again: %v", got)
	}
}

func TestAPaymentBelowThePriceDoesNotSettleABooking(t *testing.T) {
	f := newFlow()
	hooks := f.watchBookingPayments()
	resp := f.book(t, nil) // Ksh 10,000

	f.webhook("charge.success", resp.Reference, "success", "KES", 500_000) // Ksh 5,000
	if booking, payment := f.bookingStatus(resp.Reference); booking != "Pending" || payment != "Pending" {
		t.Errorf("booking = %s / %s; Ksh 5,000 is not the Ksh 10,000 price", booking, payment)
	}
	if len(hooks.told()) != 0 {
		t.Errorf("an underpaid booking was announced: %v", hooks.told())
	}

	// More than the price is fine, and an amount Paystack did not send is accepted:
	// refusing a payment it confirmed is the worse mistake.
	f.webhook("charge.success", resp.Reference, "success", "KES", 0)
	if booking, _ := f.bookingStatus(resp.Reference); booking != "Booked" {
		t.Errorf("a payment with no amount left the booking %s", booking)
	}
}

func TestABookingFromBeforePricesWereRecordedIsStillSettled(t *testing.T) {
	f := newFlow()
	f.watchBookingPayments()
	f.seedPaid(plainPhone, nov(9), "21:00 – 23:00", "8Aside")
	f.bookings.rows[0].BookingDetails.BookingStatus = "Pending"
	f.bookings.rows[0].Transaction.PaymentStatus = "Pending"
	f.bookings.rows[0].Transaction.Amount = 0 // no price on record
	ref := f.bookings.rows[0].Transaction.Reference

	f.webhook("charge.success", ref, "success", "KES", 700_000)
	if booking, _ := f.bookingStatus(ref); booking != "Booked" {
		t.Errorf("an old booking with no recorded price was left %s", booking)
	}
}

func TestAChargeThatIsNotASuccessfulShillingPaymentSettlesNothing(t *testing.T) {
	f := newFlow()
	hooks := f.watchBookingPayments()
	resp := f.book(t, nil)

	f.webhook("charge.success", resp.Reference, "success", "USD", 1_000_000)   // not shillings
	f.webhook("charge.success", resp.Reference, "abandoned", "KES", 1_000_000) // says it did not go through
	if booking, _ := f.bookingStatus(resp.Reference); booking != "Pending" || len(hooks.told()) != 0 {
		t.Errorf("booking %s, told %v; nothing should have changed", booking, hooks.told())
	}
}

func TestAFailedChargeFreesTheSlotAtOnce(t *testing.T) {
	f := newFlow()
	hooks := f.watchBookingPayments()
	resp := f.book(t, body{"date": nov(5)})
	f.h.cache.body = []byte("[]")

	// The slot is held while the prompt may still be answered.
	if rec, _ := f.initiate(body{"date": nov(5), "phoneNumber": member2Phone}); rec.Code != http.StatusConflict {
		t.Fatalf("setup: the held slot = %d", rec.Code)
	}

	if rec := f.webhook("charge.failed", resp.Reference, "failed", "KES", 0); rec.Code != http.StatusOK {
		t.Fatalf("webhook = %d", rec.Code)
	}
	if booking, payment := f.bookingStatus(resp.Reference); booking != "Failed" || payment != "Failed" {
		t.Errorf("booking = %s / %s, want Failed / Failed", booking, payment)
	}
	if f.h.cache.body != nil {
		t.Error("the calendar must be refreshed: the slot is free again")
	}
	if got := hooks.told(); !reflect.DeepEqual(got, []string{resp.Reference + " Failed"}) {
		t.Errorf("the payment page was told %v", got)
	}
	// Nobody has to wait for the cleanup worker: the slot can be booked now.
	f.book(t, body{"date": nov(5), "phoneNumber": member2Phone})
}

func TestEventsThatAreNotAChargeOutcomeChangeNothingAndTellNobody(t *testing.T) {
	f := newFlow()
	hooks := f.watchBookingPayments()
	resp := f.book(t, nil)
	f.webhook("charge.success", resp.Reference, "success", "KES", 1_000_000)
	hooks.mu.Lock()
	hooks.notified = nil
	hooks.mu.Unlock()

	for _, event := range []string{"transfer.success", "refund.processed", "charge.dispute.create", "customeridentification.success"} {
		if rec := f.webhook(event, resp.Reference, "processed", "KES", 0); rec.Code != http.StatusOK {
			t.Errorf("%s = %d", event, rec.Code)
		}
	}
	// This used to tell the customer their paid booking had failed.
	if got := hooks.told(); len(got) != 0 {
		t.Errorf("an event that is not a charge outcome told the page %v", got)
	}
	if booking, _ := f.bookingStatus(resp.Reference); booking != "Booked" {
		t.Errorf("booking = %s", booking)
	}
}

func TestAStrayFailureNeverUndoesAPaidBooking(t *testing.T) {
	f := newFlow()
	hooks := f.watchBookingPayments()
	resp := f.book(t, nil)
	f.webhook("charge.success", resp.Reference, "success", "KES", 1_000_000)

	f.webhook("charge.failed", resp.Reference, "failed", "KES", 0)
	if booking, payment := f.bookingStatus(resp.Reference); booking != "Booked" || payment != "Completed" {
		t.Errorf("a paid booking became %s / %s", booking, payment)
	}
	for _, told := range hooks.told() {
		if strings.HasSuffix(told, "Failed") {
			t.Errorf("the payer of a paid booking was told it failed: %v", hooks.told())
		}
	}
}

// A payment that lands after the booking was failed (an old prompt answered late)
// is real money, so it still settles the booking.
func TestALatePaymentStillSettlesAFailedBooking(t *testing.T) {
	f := newFlow()
	f.watchBookingPayments()
	resp := f.book(t, nil)
	f.webhook("charge.failed", resp.Reference, "failed", "KES", 0)

	f.webhook("charge.success", resp.Reference, "success", "KES", 1_000_000)
	if booking, payment := f.bookingStatus(resp.Reference); booking != "Booked" || payment != "Completed" {
		t.Errorf("late payment left the booking %s / %s", booking, payment)
	}
}

func TestTheBookingWebhookFailsSoPaystackRetriesWhenTheDatabaseDoes(t *testing.T) {
	f := newFlow()
	f.watchBookingPayments()
	resp := f.book(t, nil)

	f.bookings.failures = map[string]error{"Settle": errors.New("down")}
	if rec := f.webhook("charge.success", resp.Reference, "success", "KES", 1_000_000); rec.Code != http.StatusInternalServerError {
		t.Errorf("settling with the database down = %d, want 500 so Paystack retries", rec.Code)
	}
	f.bookings.failures = map[string]error{"FailPending": errors.New("down")}
	if rec := f.webhook("charge.failed", resp.Reference, "failed", "KES", 0); rec.Code != http.StatusInternalServerError {
		t.Errorf("failing with the database down = %d, want 500", rec.Code)
	}
	f.bookings.failures = nil
	if rec := f.webhook("charge.success", resp.Reference, "success", "KES", 1_000_000); rec.Code != http.StatusOK {
		t.Errorf("the retry = %d", rec.Code)
	}
	if booking, _ := f.bookingStatus(resp.Reference); booking != "Booked" {
		t.Errorf("after the retry the booking is %s", booking)
	}
}

func TestAWebhookForAnUnknownReferenceIsAcknowledged(t *testing.T) {
	f := newFlow()
	f.watchBookingPayments()
	for _, event := range []string{"charge.success", "charge.failed"} {
		if rec := f.webhook(event, strings.Repeat("0", 32), "success", "KES", 1_000_000); rec.Code != http.StatusOK {
			t.Errorf("%s for an unknown reference = %d, want 200 so Paystack stops retrying", event, rec.Code)
		}
	}
}

func TestThePaymentSocketReadsABookingsStatusFromTheStore(t *testing.T) {
	f := newFlow()
	f.watchBookingPayments()
	resp := f.book(t, nil)
	check := func(want string) {
		t.Helper()
		if got, err := f.h.paymentStatus(resp.Reference); err != nil || got != want {
			t.Errorf("paymentStatus = %q, %v; want %q", got, err, want)
		}
	}
	check("Pending")
	f.webhook("charge.success", resp.Reference, "success", "KES", 1_000_000)
	check("Completed")
	if _, err := f.h.paymentStatus(strings.Repeat("0", 32)); !errors.Is(err, errUnknownReference) {
		t.Errorf("unknown reference: %v", err)
	}
}

func TestBookingPaymentQueriesUseRealFieldNames(t *testing.T) {
	paths := bookingFieldPaths()
	for name, q := range map[string]any{
		"settleBookingFilter":      settleBookingFilter("r", 1_000_000),
		"settleBookingFilter(any)": settleBookingFilter("r", 0),
		"settleBookingUpdate":      settleBookingUpdate(),
		"failPendingFilter":        failPendingFilter("r"),
		"paymentStatusFilter":      paymentStatusFilter("r"),
	} {
		var refs []string
		fieldRefs(q, &refs)
		if len(refs) == 0 {
			t.Errorf("%s mentions no fields; the walker is broken", name)
		}
		for _, ref := range refs {
			if !paths[ref] {
				t.Errorf("%s uses field %q, which is not a bson field of Booking", name, ref)
			}
		}
	}
	// The price check happens inside the atomic update, and only when an amount was sent.
	if _, ok := settleBookingFilter("r", 1)["$expr"]; !ok {
		t.Error("a payment with an amount must be checked against the price in the update itself")
	}
	if _, ok := settleBookingFilter("r", 0)["$expr"]; ok {
		t.Error("an unknown amount must be accepted")
	}
	if f := failPendingFilter("r"); f["bookingDetails.bookingStatus"] != statusPending {
		t.Errorf("only a Pending booking may be failed: a paid one is never touched, got %v", f)
	}
}

func TestTheAdminBookingListIsAnObjectLikeTheOtherAdminLists(t *testing.T) {
	body, err := adminBookingsBody(nil)
	if err != nil || strings.TrimSpace(string(body)) != `{"bookings":[]}` {
		t.Errorf("no bookings = %s, %v; want an empty array inside the object", body, err)
	}
	body, err = adminBookingsBody([]models.Booking{
		{Team: models.Team{FullName: "Brian Kamau", PhoneNumber: plainPhone}, BookingDetails: models.BookingDetails{Date: nov(5), Time: "21:00 – 23:00", PitchType: "8Aside", BookingStatus: "Booked"}, Transaction: models.Transaction{Amount: 10_000}},
	})
	if err != nil {
		t.Fatal(err)
	}
	var out struct {
		Bookings []map[string]string `json:"bookings"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Bookings) != 1 || out.Bookings[0]["userName"] != "Brian Kamau" || out.Bookings[0]["amount"] != "10000" || out.Bookings[0]["status"] != "Booked" {
		t.Errorf("bookings = %v", out.Bookings)
	}
}

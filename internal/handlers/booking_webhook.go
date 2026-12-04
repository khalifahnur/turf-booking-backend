package handlers

import (
	"context"
	"errors"
	"log"
	"net/http"
	"strings"
	"time"

	"turf-booking-backend/internal/schedule"
)

// handleBookingEvent finishes a pitch-booking payment from the shared Paystack
// webhook, which has already verified the signature. It works the way the camp
// and tournament handlers do: only the outcome of a charge changes anything, a
// payment is only accepted if it is for the right currency and covers the price,
// and a failed charge frees the slot at once. It writes the response.
func (h *BookingHandler) handleBookingEvent(w http.ResponseWriter, r *http.Request, ev paystackEvent) {
	// Paystack may hang up before the write returns; the outcome must still be
	// recorded, so this does not follow the request's cancellation.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 10*time.Second)
	defer cancel()

	switch {
	case ev.Event == "charge.success":
		h.settleBooking(ctx, w, ev)
	case ev.failed():
		h.failBooking(ctx, w, ev)
	default:
		// Not an outcome of a charge (a transfer, a refund...): nothing to do, and
		// not a reason for the customer to be told the payment failed.
		w.WriteHeader(http.StatusOK)
	}
}

func (h *BookingHandler) settleBooking(ctx context.Context, w http.ResponseWriter, ev paystackEvent) {
	ref := ev.Reference

	if ev.Status != "" && !strings.EqualFold(ev.Status, "success") {
		log.Printf("Webhook ignored: reference %s charge.success carries status %q\n", ref, ev.Status)
		w.WriteHeader(http.StatusOK)
		return
	}
	if ev.Currency != "" && !strings.EqualFold(ev.Currency, "KES") {
		// The amount is only comparable to our price in shillings.
		log.Printf("[RECONCILE] booking reference %s was paid in %s, not KES; not settled\n", ref, ev.Currency)
		w.WriteHeader(http.StatusOK)
		return
	}
	if ev.AmountCents <= 0 {
		// Settled below without checking the price, because refusing a payment
		// Paystack confirmed is the worse mistake; say so, so it can be checked.
		log.Printf("[RECONCILE] booking reference %s: charge.success carried no amount; settling without comparing it to the price\n", ref)
	}

	booking, err := h.store.Settle(ctx, ref, ev.AmountCents)
	if err != nil {
		log.Printf("Failed to update DB for reference %s: %v\n", ref, err)
		w.WriteHeader(http.StatusInternalServerError) // makes Paystack retry
		return
	}
	if booking == nil {
		h.explainUnsettledBooking(ctx, ref, ev.AmountCents)
		w.WriteHeader(http.StatusOK)
		return
	}
	h.cache.invalidate()

	if want := int64(booking.Transaction.Amount) * 100; ev.AmountCents > 0 && want > 0 && ev.AmountCents != want {
		log.Printf("[RECONCILE] booking reference %s: Paystack collected %d cents, expected %d\n", ref, ev.AmountCents, want)
	}

	go func() {
		when, slot := schedule.SMSWhen(booking.BookingDetails.Date, booking.BookingDetails.Time)
		if err := h.confirmSMS(h.Config, booking.Team.PhoneNumber, booking.Team.FullName, when, slot); err != nil {
			log.Printf("[SMS_ERROR] Failed to send SMS for ref %s: %v\n", ref, err)
		}
	}()

	h.notify(ref, "Completed")
	w.WriteHeader(http.StatusOK)
}

// explainUnsettledBooking logs why a successful charge did not settle a booking,
// because every one of these needs a person to look: either it is a repeat of a
// webhook already handled, or money was taken that the booking does not reflect.
func (h *BookingHandler) explainUnsettledBooking(ctx context.Context, ref string, paidCents int64) {
	status, err := h.store.PaymentStatus(ctx, ref)
	switch {
	case errors.Is(err, errUnknownReference):
		log.Printf("[RECONCILE] booking webhook for unknown reference %s (%d cents)\n", ref, paidCents)
	case err != nil:
		log.Printf("[DB_ERROR] booking status for %s: %v\n", ref, err)
	case status == "Completed":
		log.Printf("Webhook ignored: Reference %s already processed\n", ref)
	default:
		log.Printf("[UNDERPAID] booking reference %s (%s): Paystack collected %d cents, less than the price; booking left unpaid\n", ref, status, paidCents)
	}
}

func (h *BookingHandler) failBooking(ctx context.Context, w http.ResponseWriter, ev paystackEvent) {
	moved, err := h.store.FailPending(ctx, ev.Reference)
	if err != nil {
		log.Printf("Failed to update DB for reference %s: %v\n", ev.Reference, err)
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	if moved {
		h.cache.invalidate() // the slot is free again
	}
	// Only tell the customer it failed when it did. A paid booking must never be
	// shown as failed by a stray event, and an already-failed one is told again in
	// case the first message was missed.
	if moved || h.statusIs(ctx, ev.Reference, "Failed") {
		h.notify(ev.Reference, "Failed")
	}
	w.WriteHeader(http.StatusOK)
}

func (h *BookingHandler) statusIs(ctx context.Context, ref, want string) bool {
	got, err := h.store.PaymentStatus(ctx, ref)
	return err == nil && got == want
}

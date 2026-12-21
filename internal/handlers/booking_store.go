package handlers

import (
	"context"
	"errors"
	"log"
	"time"

	"turf-booking-backend/internal/models"
	"turf-booking-backend/internal/schedule"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

// bookingStore is what taking a booking needs from storage. It is an interface
// so the booking and pricing rules can be tested against an in-memory fake; the
// MongoDB implementation below is the real one.
type bookingStore interface {
	// Occupancy is what is already on the pitch on a date.
	Occupancy(ctx context.Context, date string) ([]schedule.Occupancy, error)
	Insert(ctx context.Context, b models.Booking) error
	// MarkFailed fails the booking with this payment reference.
	MarkFailed(ctx context.Context, reference string) error
	// MemberMonth is where a number stands with the member discount in a month
	// ("2026-11").
	MemberMonth(ctx context.Context, phone, month string) (MemberMonth, error)
	// MemberMonths is MemberMonth for every number that has booked in the month.
	MemberMonths(ctx context.Context, month string) (map[string]MemberMonth, error)
	// Settle moves the booking with this payment reference to paid and returns it.
	// It returns nil, nil when nothing was settled: the reference is unknown, it
	// was already paid (which makes a repeated webhook harmless), or paidCents is
	// positive but less than the price recorded on the booking. A paidCents of 0
	// means the amount is unknown and is accepted, since refusing a payment
	// Paystack confirmed is the worse error; so is a booking from before prices
	// were recorded.
	Settle(ctx context.Context, reference string, paidCents int64) (*models.Booking, error)
	// FailPending fails the booking with this reference if it is still Pending and
	// reports whether it did; a paid one is never touched.
	FailPending(ctx context.Context, reference string) (bool, error)
	// PaymentStatus is the booking's payment status ("Pending", "Completed" or
	// "Failed"), or errUnknownReference.
	PaymentStatus(ctx context.Context, reference string) (string, error)
	// ExportBookings is what the dashboard lists (see bookingListClauses), for
	// sessions on dates from..to inclusive (either may be ""), oldest first. When
	// paidOnly is set, bookings still waiting for their payment are left out. It
	// returns errTooManyBookings rather than a partial list.
	ExportBookings(ctx context.Context, from, to string, paidOnly bool) ([]models.Booking, error)
}

// MemberMonth is where a number stands with the member discount in a month.
type MemberMonth struct {
	// Paid is how many 8-a-side 2 hour sessions the number has paid for in the
	// month, whoever it was booked by: these are the sessions that count towards
	// the discount. Sessions still waiting for their payment do not, so a member
	// cannot reach the discount by starting bookings they never pay for.
	Paid int
	// DiscountHeld is true once the month's discount has been given: a
	// member-priced session is paid for, or is still waiting for its payment.
	DiscountHeld bool
}

// ---- MongoDB queries --------------------------------------------------------
// Plain functions that only build filters, so tests can check them against the
// BSON field names without a database.

func occupancyFilter(date string) bson.M {
	return bson.M{
		"bookingDetails.date":          date,
		"bookingDetails.bookingStatus": bson.M{"$in": occupyingStatuses},
	}
}

// memberMonthFilter matches the 8-a-side bookings that hold a place in a month,
// optionally for one number. A session counts towards the month its date is in,
// whenever it was booked. Which of them are 2 hour sessions is worked out from
// the stored time (summariseMemberMonths), because a time is stored as text.
func memberMonthFilter(phone, from, to string) bson.M {
	f := bson.M{
		"bookingDetails.pitchType":     schedule.Pitch8Aside,
		"bookingDetails.date":          bson.M{"$gte": from, "$lt": to},
		"bookingDetails.bookingStatus": bson.M{"$in": occupyingStatuses},
	}
	if phone != "" {
		f["team.phoneNumber"] = phone
	}
	return f
}

// memberMonthFields are the only fields summariseMemberMonths reads.
var memberMonthFields = bson.M{
	"team.phoneNumber":             1,
	"bookingDetails.pitchType":     1,
	"bookingDetails.time":          1,
	"bookingDetails.bookingStatus": 1,
	"transaction.discount":         1,
}

// summariseMemberMonths turns the bookings memberMonthFilter matched into where
// each number stands. Anything it cannot read (a time that is not a range) is
// not counted, which leaves the member at the standard price.
func summariseMemberMonths(bookings []models.Booking) map[string]MemberMonth {
	out := map[string]MemberMonth{}
	for _, b := range bookings {
		start, end, ok := schedule.ParseStoredRange(b.BookingDetails.Time)
		if !ok || !schedule.MemberEligible(b.BookingDetails.PitchType, end-start) {
			continue
		}
		m := out[b.Team.PhoneNumber]
		if isPaid(b.BookingDetails.BookingStatus) {
			m.Paid++
		}
		if b.Transaction.Discount == models.DiscountMember {
			m.DiscountHeld = true
		}
		out[b.Team.PhoneNumber] = m
	}
	return out
}

// isPaid is true for a booking whose payment has landed ("Confirmed" only
// exists in older rows).
func isPaid(status string) bool { return status == statusBooked || status == statusConfirmed }

// legacyPaymentStatusField is where bookings saved before payments moved into
// `transaction` kept their payment status. It is still matched so those bookings
// stay listed.
const legacyPaymentStatusField = "paymentDetails.paymentStatus"

// maxExportBookings bounds one export, so a download can never be asked to hold
// the whole history in memory.
const maxExportBookings = 50_000

// errTooManyBookings means an export range holds more than maxExportBookings.
var errTooManyBookings = errors.New("too many bookings to export")

// bookingListClauses are the bookings the dashboard, its export and the public
// calendar care about: those that are paid, and (unless paidOnly) those still
// waiting for their payment. Failed bookings are in neither.
func bookingListClauses(paidOnly bool) bson.A {
	paid := bson.A{
		bson.M{"transaction.paymentStatus": "Completed"},
		bson.M{legacyPaymentStatusField: "Completed"},
		bson.M{"bookingDetails.bookingStatus": bson.M{"$in": []string{statusBooked, statusConfirmed}}},
	}
	if paidOnly {
		return paid
	}
	return append(paid, bson.M{"bookingDetails.bookingStatus": statusPending})
}

// bookingExportFilter matches the listed bookings whose session is on a date from
// from to to inclusive. Dates are YYYY-MM-DD strings, which compare in date
// order; an empty bound is left open.
func bookingExportFilter(from, to string, paidOnly bool) bson.M {
	f := bson.M{"$or": bookingListClauses(paidOnly)}
	dates := bson.M{}
	if from != "" {
		dates["$gte"] = from
	}
	if to != "" {
		dates["$lt"] = dayAfter(to)
	}
	if len(dates) > 0 {
		f["bookingDetails.date"] = dates
	}
	return f
}

// dayAfter is the date after a YYYY-MM-DD date, so "to" can be inclusive while the
// filter stays a plain less-than.
func dayAfter(date string) string {
	day, err := time.Parse("2006-01-02", date)
	if err != nil {
		return date
	}
	return day.AddDate(0, 0, 1).Format("2006-01-02")
}

// settleBookingFilter matches the booking a successful charge settles. The
// amount is compared inside the same atomic update as the status change, so a
// payment that is short of the price can never be settled by a race. A booking
// from before prices were recorded has no amount, which compares lower than any
// number, so it passes.
func settleBookingFilter(reference string, paidCents int64) bson.M {
	f := bson.M{
		"transaction.reference":     reference,
		"transaction.paymentStatus": bson.M{"$ne": "Completed"},
	}
	if paidCents > 0 {
		f["$expr"] = bson.M{"$gte": bson.A{paidCents, bson.M{"$multiply": bson.A{"$transaction.amount", 100}}}}
	}
	return f
}

func settleBookingUpdate() bson.M {
	return bson.M{"$set": bson.M{
		"transaction.paymentStatus":    "Completed",
		"bookingDetails.bookingStatus": statusBooked,
	}}
}

func failPendingFilter(reference string) bson.M {
	return bson.M{"transaction.reference": reference, "bookingDetails.bookingStatus": statusPending}
}

func paymentStatusFilter(reference string) bson.M {
	return bson.M{"transaction.reference": reference}
}

func failBookingFilter(reference string) bson.M {
	return bson.M{"transaction.reference": reference}
}

func failBookingUpdate() bson.M {
	return bson.M{"$set": bson.M{
		"transaction.paymentStatus":    "Failed",
		"bookingDetails.bookingStatus": "Failed",
	}}
}

type mongoBookingStore struct{ c *mongo.Collection }

func (s *mongoBookingStore) Occupancy(ctx context.Context, date string) ([]schedule.Occupancy, error) {
	cursor, err := s.c.Find(ctx, occupancyFilter(date),
		options.Find().SetProjection(bson.M{"bookingDetails.time": 1, "bookingDetails.pitchType": 1}))
	if err != nil {
		return nil, err
	}
	defer func() { _ = cursor.Close(ctx) }()

	var existing []models.Booking
	if err := cursor.All(ctx, &existing); err != nil {
		return nil, err
	}
	return toOccupancy(existing, date), nil
}

func (s *mongoBookingStore) Insert(ctx context.Context, b models.Booking) error {
	_, err := s.c.InsertOne(ctx, b)
	return err
}

func (s *mongoBookingStore) MarkFailed(ctx context.Context, reference string) error {
	_, err := s.c.UpdateOne(ctx, failBookingFilter(reference), failBookingUpdate())
	return err
}

func (s *mongoBookingStore) memberMonths(ctx context.Context, phone, month string) (map[string]MemberMonth, error) {
	from, to, err := schedule.MonthBounds(month)
	if err != nil {
		return nil, err
	}
	cursor, err := s.c.Find(ctx, memberMonthFilter(phone, from, to), options.Find().SetProjection(memberMonthFields))
	if err != nil {
		return nil, err
	}
	defer func() { _ = cursor.Close(ctx) }()

	var found []models.Booking
	if err := cursor.All(ctx, &found); err != nil {
		return nil, err
	}
	return summariseMemberMonths(found), nil
}

func (s *mongoBookingStore) MemberMonth(ctx context.Context, phone, month string) (MemberMonth, error) {
	months, err := s.memberMonths(ctx, phone, month)
	return months[phone], err
}

func (s *mongoBookingStore) MemberMonths(ctx context.Context, month string) (map[string]MemberMonth, error) {
	return s.memberMonths(ctx, "", month)
}

func (s *mongoBookingStore) Settle(ctx context.Context, reference string, paidCents int64) (*models.Booking, error) {
	var b models.Booking
	err := s.c.FindOneAndUpdate(ctx,
		settleBookingFilter(reference, paidCents),
		settleBookingUpdate(),
		options.FindOneAndUpdate().SetReturnDocument(options.After),
	).Decode(&b)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &b, nil
}

func (s *mongoBookingStore) FailPending(ctx context.Context, reference string) (bool, error) {
	res, err := s.c.UpdateOne(ctx, failPendingFilter(reference), failBookingUpdate())
	if err != nil {
		return false, err
	}
	return res.ModifiedCount > 0, nil
}

func (s *mongoBookingStore) PaymentStatus(ctx context.Context, reference string) (string, error) {
	var b models.Booking
	err := s.c.FindOne(ctx, paymentStatusFilter(reference),
		options.FindOne().SetProjection(bson.M{"transaction.paymentStatus": 1})).Decode(&b)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return "", errUnknownReference
	}
	if err != nil {
		return "", err
	}
	return b.Transaction.PaymentStatus, nil
}

func (s *mongoBookingStore) ExportBookings(ctx context.Context, from, to string, paidOnly bool) ([]models.Booking, error) {
	cursor, err := s.c.Find(ctx, bookingExportFilter(from, to, paidOnly), options.Find().
		SetSort(bson.D{{Key: "bookingDetails.date", Value: 1}, {Key: "bookingDetails.createdAt", Value: 1}}).
		SetLimit(maxExportBookings+1))
	if err != nil {
		return nil, err
	}
	defer func() { _ = cursor.Close(ctx) }()

	var found []models.Booking
	if err := cursor.All(ctx, &found); err != nil {
		return nil, err
	}
	if len(found) > maxExportBookings {
		return nil, errTooManyBookings
	}
	return found, nil
}

// logMarkFailed is what the booking flow does when it cannot mark a booking
// failed: the cleanup worker removes unpaid bookings anyway, so it only logs.
func logMarkFailed(err error) {
	if err != nil {
		log.Printf("[DB_ERROR] mark booking failed: %v", err)
	}
}

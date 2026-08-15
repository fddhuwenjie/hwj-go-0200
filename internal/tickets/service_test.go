package tickets

import (
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"
)

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

func newTestService(t *testing.T, capacity int) (*Service, *fakeClock) {
	t.Helper()
	clock := &fakeClock{now: time.Date(2026, 8, 15, 8, 0, 0, 0, time.UTC)}
	service := NewService(clock, time.Minute)
	_, err := service.CreateShow(ShowConfig{
		ID: "show-1", Name: "测试演出", Starts: clock.Now().Add(time.Hour),
		Tiers: []TierConfig{{Name: "A", Capacity: capacity}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return service, clock
}

func reserve(t *testing.T, service *Service, requestID, customer string, quantity int) Order {
	t.Helper()
	holdTTL := time.Minute
	order, err := service.Reserve(ReserveRequest{
		RequestID: requestID, ShowID: "show-1", Tier: "A", CustomerID: customer,
		Quantity: quantity, HoldTTL: &holdTTL,
	})
	if err != nil {
		t.Fatal(err)
	}
	return order
}

func TestExpirationPromotesStrictFIFO(t *testing.T) {
	service, clock := newTestService(t, 2)
	first := reserve(t, service, "r1", "c1", 2)
	second := reserve(t, service, "r2", "c2", 2)
	third := reserve(t, service, "r3", "c3", 1)
	if first.Status != StatusHeld || second.Status != StatusWaiting || third.Status != StatusWaiting {
		t.Fatalf("unexpected initial states: %s %s %s", first.Status, second.Status, third.Status)
	}

	clock.Advance(time.Minute)
	if got := service.SweepExpired(); got != 1 {
		t.Fatalf("expired=%d, want 1", got)
	}
	second, _ = service.GetOrder(second.ID)
	third, _ = service.GetOrder(third.ID)
	if second.Status != StatusHeld || third.Status != StatusWaiting {
		t.Fatalf("FIFO promotion failed: second=%s third=%s", second.Status, third.Status)
	}
}

func TestCancelReturnsInventoryAndPromotes(t *testing.T) {
	service, _ := newTestService(t, 1)
	first := reserve(t, service, "r1", "c1", 1)
	second := reserve(t, service, "r2", "c2", 1)
	confirmed, err := service.Confirm(first.ID, "confirm-1")
	if err != nil || confirmed.Status != StatusConfirmed {
		t.Fatalf("confirm: order=%+v err=%v", confirmed, err)
	}
	cancelled, err := service.Cancel(first.ID, "cancel-1")
	if err != nil || cancelled.Status != StatusCancelled {
		t.Fatalf("cancel: order=%+v err=%v", cancelled, err)
	}
	second, _ = service.GetOrder(second.ID)
	if second.Status != StatusHeld {
		t.Fatalf("waiting order status=%s, want held", second.Status)
	}
}

func TestConfirmKeepsInventorySingleTicket(t *testing.T) {
	service, _ := newTestService(t, 1)
	first := reserve(t, service, "r1", "c1", 1)
	second := reserve(t, service, "r2", "c2", 1)
	if first.Status != StatusHeld || second.Status != StatusWaiting {
		t.Fatalf("initial states: first=%s second=%s", first.Status, second.Status)
	}

	confirmed, err := service.Confirm(first.ID, "confirm-1")
	if err != nil || confirmed.Status != StatusConfirmed {
		t.Fatalf("confirm: order=%+v err=%v", confirmed, err)
	}

	show, _ := service.GetShow("show-1")
	if show.Tiers[0].Available != 0 {
		t.Fatalf("available=%d, want 0 (confirm must keep inventory occupied)", show.Tiers[0].Available)
	}

	second, _ = service.GetOrder(second.ID)
	if second.Status != StatusWaiting {
		t.Fatalf("waiting order promoted after confirm: status=%s, want waiting", second.Status)
	}

	third := reserve(t, service, "r3", "c3", 1)
	if third.Status != StatusWaiting {
		t.Fatalf("new reservation status=%s, want waiting (confirmed seat must not be re-occupied)", third.Status)
	}
}

func TestConfirmKeepsInventoryMultipleTickets(t *testing.T) {
	service, _ := newTestService(t, 3)
	first := reserve(t, service, "r1", "c1", 2)
	second := reserve(t, service, "r2", "c2", 2)
	if first.Status != StatusHeld || second.Status != StatusWaiting {
		t.Fatalf("initial states: first=%s second=%s", first.Status, second.Status)
	}

	confirmed, err := service.Confirm(first.ID, "confirm-1")
	if err != nil || confirmed.Status != StatusConfirmed {
		t.Fatalf("confirm: order=%+v err=%v", confirmed, err)
	}

	show, _ := service.GetShow("show-1")
	if show.Tiers[0].Available != 1 {
		t.Fatalf("available=%d, want 1 (confirm must keep the 2 confirmed seats occupied)", show.Tiers[0].Available)
	}

	second, _ = service.GetOrder(second.ID)
	if second.Status != StatusWaiting {
		t.Fatalf("waiting order promoted after confirm: status=%s, want waiting", second.Status)
	}

	cancelled, err := service.Cancel(first.ID, "cancel-1")
	if err != nil || cancelled.Status != StatusCancelled {
		t.Fatalf("cancel: order=%+v err=%v", cancelled, err)
	}
	second, _ = service.GetOrder(second.ID)
	if second.Status != StatusHeld {
		t.Fatalf("waiting order not promoted after cancel: status=%s, want held", second.Status)
	}
	show, _ = service.GetShow("show-1")
	if show.Tiers[0].Available != 1 {
		t.Fatalf("available=%d, want 1 after cancel and promotion", show.Tiers[0].Available)
	}
}

func TestPromotionDoesNotSkipQueueHead(t *testing.T) {
	service, _ := newTestService(t, 4)
	reserve(t, service, "r1", "c1", 2)
	filler := reserve(t, service, "r2", "c2", 1)
	second := reserve(t, service, "r3", "c3", 3)
	third := reserve(t, service, "r4", "c4", 1)
	if _, err := service.Cancel(filler.ID, "cancel-1"); err != nil {
		t.Fatal(err)
	}
	second, _ = service.GetOrder(second.ID)
	third, _ = service.GetOrder(third.ID)
	if second.Status != StatusWaiting || third.Status != StatusWaiting {
		t.Fatalf("queue head was skipped: second=%s third=%s", second.Status, third.Status)
	}
	show, err := service.GetShow("show-1")
	if err != nil {
		t.Fatal(err)
	}
	if show.Tiers[0].Available != 2 {
		t.Fatalf("available=%d, want 2", show.Tiers[0].Available)
	}
}

func TestIdempotencyReplayAndConflict(t *testing.T) {
	service, _ := newTestService(t, 2)
	one := reserve(t, service, "same", "c1", 1)
	two := reserve(t, service, "same", "c1", 1)
	if one.ID != two.ID {
		t.Fatalf("duplicate request created %s and %s", one.ID, two.ID)
	}
	_, err := service.Reserve(ReserveRequest{RequestID: "same", ShowID: "show-1", Tier: "A", CustomerID: "c2", Quantity: 1})
	if !errors.Is(err, ErrIdempotencyReuse) {
		t.Fatalf("error=%v, want ErrIdempotencyReuse", err)
	}
}

func TestConcurrentReservationsNeverOversell(t *testing.T) {
	service, _ := newTestService(t, 10)
	const workers = 100
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, err := service.Reserve(ReserveRequest{
				RequestID: "req-" + time.Unix(int64(i), 0).Format("150405"), ShowID: "show-1",
				Tier: "A", CustomerID: "customer", Quantity: 1, HoldTTL: durationPointer(time.Minute),
			})
			if err != nil {
				t.Errorf("reserve %d: %v", i, err)
			}
		}(i)
	}
	wg.Wait()

	held, waiting := 0, 0
	service.mu.Lock()
	for _, state := range service.orders {
		switch state.order.Status {
		case StatusHeld:
			held += state.order.Quantity
		case StatusWaiting:
			waiting++
		}
	}
	service.mu.Unlock()
	if held != 10 || waiting != workers-10 {
		t.Fatalf("held=%d waiting=%d", held, waiting)
	}
}

func durationPointer(value time.Duration) *time.Duration {
	return &value
}

func TestReserveTTLDefaultAndExplicitValidation(t *testing.T) {
	service, clock := newTestService(t, 2)
	defaultOrder, err := service.Reserve(ReserveRequest{
		RequestID: "default", ShowID: "show-1", Tier: "A", CustomerID: "default", Quantity: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if defaultOrder.ExpiresAt == nil || defaultOrder.ExpiresAt.Sub(clock.Now()) != time.Minute {
		t.Fatalf("default expiry=%v, want one minute", defaultOrder.ExpiresAt)
	}

	before, err := service.GetShow("show-1")
	if err != nil {
		t.Fatal(err)
	}
	for index, invalid := range []time.Duration{0, -time.Second} {
		_, err := service.Reserve(ReserveRequest{
			RequestID: fmt.Sprintf("invalid-%d", index), ShowID: "show-1", Tier: "A", CustomerID: "invalid", Quantity: 1, HoldTTL: &invalid,
		})
		if !errors.Is(err, ErrInvalid) {
			t.Fatalf("TTL %s error=%v, want ErrInvalid", invalid, err)
		}
	}
	after, err := service.GetShow("show-1")
	if err != nil {
		t.Fatal(err)
	}
	queueLength := len(service.shows["show-1"].tiers["A"].waiting)
	if before.Tiers[0].Available != after.Tiers[0].Available || len(service.orders) != 1 || queueLength != 0 {
		t.Fatalf("invalid TTL changed state: before=%+v after=%+v orders=%d queue=%d", before, after, len(service.orders), queueLength)
	}
}

func TestReserveReplayAfterExpiryPreservesIdentityAndInventory(t *testing.T) {
	service, clock := newTestService(t, 1)
	first := reserve(t, service, "reserve-replay", "c1", 1)
	clock.Advance(time.Minute)
	if expired := service.SweepExpired(); expired != 1 {
		t.Fatalf("expired=%d, want 1", expired)
	}
	replayed := reserve(t, service, "reserve-replay", "c1", 1)
	if replayed.ID != first.ID || replayed.Status != StatusExpired {
		t.Fatalf("replay=%+v, want original expired order %s", replayed, first.ID)
	}
	show, _ := service.GetShow("show-1")
	if show.Tiers[0].Available != 1 || len(service.orders) != 1 {
		t.Fatalf("replay changed state: available=%d orders=%d", show.Tiers[0].Available, len(service.orders))
	}
}

func TestCancelReplayAfterPromotionDoesNotMutateAgain(t *testing.T) {
	service, _ := newTestService(t, 1)
	first := reserve(t, service, "reserve-1", "c1", 1)
	second := reserve(t, service, "reserve-2", "c2", 1)
	cancelled, err := service.Cancel(first.ID, "cancel-replay")
	if err != nil {
		t.Fatal(err)
	}
	replayed, err := service.Cancel(first.ID, "cancel-replay")
	if err != nil || replayed.ID != cancelled.ID || replayed.Status != StatusCancelled {
		t.Fatalf("cancel replay=%+v err=%v", replayed, err)
	}
	second, _ = service.GetOrder(second.ID)
	show, _ := service.GetShow("show-1")
	queueLength := len(service.shows["show-1"].tiers["A"].waiting)
	if second.Status != StatusHeld || show.Tiers[0].Available != 0 || queueLength != 0 {
		t.Fatalf("cancel replay changed promoted state: second=%s available=%d queue=%d", second.Status, show.Tiers[0].Available, queueLength)
	}
}

func TestRequestIDReuseAcrossOperationsIsAtomic(t *testing.T) {
	service, _ := newTestService(t, 1)
	order := reserve(t, service, "shared-key", "c1", 1)
	if _, err := service.Confirm(order.ID, "shared-key"); !errors.Is(err, ErrIdempotencyReuse) {
		t.Fatalf("error=%v, want ErrIdempotencyReuse", err)
	}
	current, _ := service.GetOrder(order.ID)
	show, _ := service.GetShow("show-1")
	if current.Status != StatusHeld || show.Tiers[0].Available != 0 || len(service.orders) != 1 {
		t.Fatalf("cross-operation reuse changed state: order=%+v show=%+v orders=%d", current, show, len(service.orders))
	}
}

func TestCreateShowRejectsUnsafePathSegmentWithoutMutation(t *testing.T) {
	clock := &fakeClock{now: time.Date(2026, 8, 15, 8, 0, 0, 0, time.UTC)}
	service := NewService(clock, time.Minute)
	invalidIDs := []string{"", " ", " concert", "concert ", ".", "..", "concert/one", `concert\one`, "concert\x00one", "concert\none"}
	for _, id := range invalidIDs {
		_, err := service.CreateShow(ShowConfig{
			ID: id, Name: "无效场次", Starts: clock.Now().Add(time.Hour),
			Tiers: []TierConfig{{Name: "A", Capacity: 1}},
		})
		if !errors.Is(err, ErrInvalid) {
			t.Fatalf("ID %q error=%v, want ErrInvalid", id, err)
		}
		if len(service.shows) != 0 {
			t.Fatalf("ID %q rejection inserted show: %d", id, len(service.shows))
		}
	}
	created, err := service.CreateShow(ShowConfig{
		ID: "演出%3F-一", Name: "有效场次", Starts: clock.Now().Add(time.Hour),
		Tiers: []TierConfig{{Name: "A", Capacity: 1}},
	})
	if err != nil || created.ID != "演出%3F-一" || len(service.shows) != 1 {
		t.Fatalf("valid ID creation failed: show=%+v err=%v count=%d", created, err, len(service.shows))
	}
}

func TestReserveStructuralFingerprintRejectsNULBoundaryCollisionAtomically(t *testing.T) {
	clock := &fakeClock{now: time.Date(2026, 8, 15, 8, 0, 0, 0, time.UTC)}
	service := NewService(clock, time.Minute)
	_, err := service.CreateShow(ShowConfig{
		ID: "show-safe", Name: "碰撞测试", Starts: clock.Now().Add(time.Hour),
		Tiers: []TierConfig{{Name: "A\x00B", Capacity: 1}, {Name: "A", Capacity: 1}},
	})
	if err != nil {
		t.Fatal(err)
	}
	first, err := service.Reserve(ReserveRequest{
		RequestID: "shared", ShowID: "show-safe", Tier: "A\x00B", CustomerID: "C", Quantity: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = service.Reserve(ReserveRequest{
		RequestID: "shared", ShowID: "show-safe", Tier: "A", CustomerID: "B\x00C", Quantity: 1,
	})
	if !errors.Is(err, ErrIdempotencyReuse) {
		t.Fatalf("collision error=%v, want ErrIdempotencyReuse", err)
	}
	if len(service.orders) != 1 || service.nextID != 1 || service.shows["show-safe"].tiers["A"].available != 1 || service.shows["show-safe"].tiers["A\x00B"].available != 0 {
		t.Fatalf("collision changed state: orders=%d nextID=%d tiers=%+v", len(service.orders), service.nextID, service.shows["show-safe"].tiers)
	}
	next, err := service.Reserve(ReserveRequest{
		RequestID: "next", ShowID: "show-safe", Tier: "A", CustomerID: "B\x00C", Quantity: 1,
	})
	if err != nil || next.ID != "ord-00000002" || first.ID != "ord-00000001" {
		t.Fatalf("rejected collision changed next identity: first=%+v next=%+v err=%v", first, next, err)
	}
}

func TestTransitionFingerprintsSeparateDifferentOrders(t *testing.T) {
	for _, operation := range []string{"confirm", "cancel"} {
		t.Run(operation, func(t *testing.T) {
			service, _ := newTestService(t, 2)
			first := reserve(t, service, "reserve-1", "c1", 1)
			second := reserve(t, service, "reserve-2", "c2", 1)
			var err error
			if operation == "confirm" {
				_, err = service.Confirm(first.ID, "transition-shared")
				if err == nil {
					_, err = service.Confirm(second.ID, "transition-shared")
				}
			} else {
				_, err = service.Cancel(first.ID, "transition-shared")
				if err == nil {
					_, err = service.Cancel(second.ID, "transition-shared")
				}
			}
			if !errors.Is(err, ErrIdempotencyReuse) {
				t.Fatalf("%s different order error=%v, want ErrIdempotencyReuse", operation, err)
			}
			current, getErr := service.GetOrder(second.ID)
			if getErr != nil || current.Status != StatusHeld {
				t.Fatalf("%s conflict changed second order: %+v err=%v", operation, current, getErr)
			}
		})
	}
}

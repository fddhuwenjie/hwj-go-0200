package httpapi

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"example.com/ticketwait/internal/tickets"
)

type fixedClock struct {
	now time.Time
}

func (clock fixedClock) Now() time.Time { return clock.now }

func TestHTTPReservationLifecycle(t *testing.T) {
	service := tickets.NewService(nil, time.Minute)
	handler := New(service)
	request(t, handler, http.MethodPost, "/v1/shows", map[string]any{
		"id": "concert", "name": "演唱会", "starts_at": time.Now().UTC().Add(time.Hour),
		"tiers": []map[string]any{{"name": "A", "capacity": 1}},
	}, http.StatusCreated, nil)

	var order tickets.Order
	request(t, handler, http.MethodPost, "/v1/orders", map[string]any{
		"request_id": "reserve-1", "show_id": "concert", "tier": "A", "customer_id": "u1", "quantity": 1, "ttl_seconds": 60,
	}, http.StatusCreated, &order)
	if order.Status != tickets.StatusHeld {
		t.Fatalf("status=%s, want held", order.Status)
	}
	request(t, handler, http.MethodPost, "/v1/orders/"+order.ID+"/confirm", map[string]any{"request_id": "confirm-1"}, http.StatusOK, &order)
	if order.Status != tickets.StatusConfirmed {
		t.Fatalf("status=%s, want confirmed", order.Status)
	}
	request(t, handler, http.MethodGet, "/v1/orders/"+order.ID, nil, http.StatusOK, &order)
}

func TestHTTPConfirmKeepsInventoryOccupied(t *testing.T) {
	service := tickets.NewService(nil, time.Minute)
	handler := New(service)
	request(t, handler, http.MethodPost, "/v1/shows", map[string]any{
		"id": "concert", "name": "演唱会", "starts_at": time.Now().UTC().Add(time.Hour),
		"tiers": []map[string]any{{"name": "A", "capacity": 1}},
	}, http.StatusCreated, nil)

	var order tickets.Order
	request(t, handler, http.MethodPost, "/v1/orders", map[string]any{
		"request_id": "reserve-1", "show_id": "concert", "tier": "A", "customer_id": "u1", "quantity": 1,
	}, http.StatusCreated, &order)
	if order.Status != tickets.StatusHeld {
		t.Fatalf("status=%s, want held", order.Status)
	}

	request(t, handler, http.MethodPost, "/v1/orders/"+order.ID+"/confirm", map[string]any{"request_id": "confirm-1"}, http.StatusOK, &order)
	if order.Status != tickets.StatusConfirmed {
		t.Fatalf("status=%s, want confirmed", order.Status)
	}

	var show tickets.ShowSnapshot
	request(t, handler, http.MethodGet, "/v1/shows/concert", nil, http.StatusOK, &show)
	if show.Tiers[0].Available != 0 {
		t.Fatalf("available=%d, want 0 after confirm (inventory must stay occupied)", show.Tiers[0].Available)
	}

	var waiter tickets.Order
	request(t, handler, http.MethodPost, "/v1/orders", map[string]any{
		"request_id": "reserve-2", "show_id": "concert", "tier": "A", "customer_id": "u2", "quantity": 1,
	}, http.StatusCreated, &waiter)
	if waiter.Status != tickets.StatusWaiting {
		t.Fatalf("new reservation status=%s, want waiting (confirmed seat must not be re-occupied)", waiter.Status)
	}

	request(t, handler, http.MethodPost, "/v1/orders/"+order.ID+"/cancel", map[string]any{"request_id": "cancel-1"}, http.StatusOK, &order)
	if order.Status != tickets.StatusCancelled {
		t.Fatalf("status=%s, want cancelled", order.Status)
	}
	request(t, handler, http.MethodGet, "/v1/shows/concert", nil, http.StatusOK, &show)
	if show.Tiers[0].Available != 0 {
		t.Fatalf("available=%d, want 0 after cancel promotes waiter", show.Tiers[0].Available)
	}
	var promoted tickets.Order
	request(t, handler, http.MethodGet, "/v1/orders/"+waiter.ID, nil, http.StatusOK, &promoted)
	if promoted.Status != tickets.StatusHeld {
		t.Fatalf("waiter status=%s, want held after confirmed order cancelled", promoted.Status)
	}
}

func TestHTTPRejectsUnknownFields(t *testing.T) {
	handler := New(tickets.NewService(nil, time.Minute))
	request(t, handler, http.MethodPost, "/v1/orders", map[string]any{"unexpected": true}, http.StatusBadRequest, nil)
}

func TestHTTPTTLOmissionUsesDefault(t *testing.T) {
	clock := fixedClock{now: time.Date(2026, 8, 15, 8, 0, 0, 0, time.UTC)}
	handler := reservationHandler(t, clock, 90*time.Second)
	var order tickets.Order
	request(t, handler, http.MethodPost, "/v1/orders", reservationBody("default-ttl", nil, false), http.StatusCreated, &order)
	if order.ExpiresAt == nil || order.ExpiresAt.Sub(order.CreatedAt) != 90*time.Second {
		t.Fatalf("default TTL expiry=%v created=%v", order.ExpiresAt, order.CreatedAt)
	}
}

func TestHTTPExplicitTTLBoundaries(t *testing.T) {
	clock := fixedClock{now: time.Date(2026, 8, 15, 8, 0, 0, 0, time.UTC)}
	for _, test := range []struct {
		name string
		ttl  int64
	}{
		{name: "one_second", ttl: 1},
		{name: "largest_safe", ttl: maxTTLSeconds},
	} {
		t.Run(test.name, func(t *testing.T) {
			handler := reservationHandler(t, clock, time.Minute)
			var order tickets.Order
			request(t, handler, http.MethodPost, "/v1/orders", reservationBody("valid", test.ttl, true), http.StatusCreated, &order)
			if order.ExpiresAt == nil || order.ExpiresAt.Sub(order.CreatedAt) != time.Duration(test.ttl)*time.Second {
				t.Fatalf("TTL %d expiry=%v created=%v", test.ttl, order.ExpiresAt, order.CreatedAt)
			}
		})
	}
}

func TestHTTPInvalidTTLDoesNotMutateOrdersInventoryOrQueue(t *testing.T) {
	clock := fixedClock{now: time.Date(2026, 8, 15, 8, 0, 0, 0, time.UTC)}
	for _, test := range []struct {
		name string
		ttl  any
	}{
		{name: "zero", ttl: int64(0)},
		{name: "negative", ttl: int64(-1)},
		{name: "duration_overflow", ttl: maxTTLSeconds + 1},
		{name: "largest_json_integer", ttl: int64(1<<63 - 1)},
		{name: "null", ttl: nil},
		{name: "fractional", ttl: 1.5},
	} {
		t.Run(test.name, func(t *testing.T) {
			handler := reservationHandler(t, clock, time.Minute)
			request(t, handler, http.MethodPost, "/v1/orders", reservationBody("invalid", test.ttl, true), http.StatusBadRequest, nil)

			var before tickets.ShowSnapshot
			request(t, handler, http.MethodGet, "/v1/shows/concert", nil, http.StatusOK, &before)
			if before.Tiers[0].Available != 1 {
				t.Fatalf("invalid TTL changed inventory: %+v", before)
			}

			var valid tickets.Order
			request(t, handler, http.MethodPost, "/v1/orders", reservationBody("valid", int64(1), true), http.StatusCreated, &valid)
			if valid.ID != "ord-00000001" || valid.Status != tickets.StatusHeld {
				t.Fatalf("invalid TTL changed order or queue state: %+v", valid)
			}
			var after tickets.ShowSnapshot
			request(t, handler, http.MethodGet, "/v1/shows/concert", nil, http.StatusOK, &after)
			if after.Tiers[0].Available != 0 {
				t.Fatalf("valid reservation changed inventory more than once: %+v", after)
			}
		})
	}
}

func TestHTTPChangingOnlyValidTTLChangesOnlyExpiry(t *testing.T) {
	clock := fixedClock{now: time.Date(2026, 8, 15, 8, 0, 0, 0, time.UTC)}
	orders := make([]tickets.Order, 0, 2)
	for _, seconds := range []int64{1, 120} {
		handler := reservationHandler(t, clock, time.Minute)
		var order tickets.Order
		request(t, handler, http.MethodPost, "/v1/orders", reservationBody("same-request", seconds, true), http.StatusCreated, &order)
		orders = append(orders, order)
	}
	first, second := orders[0], orders[1]
	firstExpiry, secondExpiry := first.ExpiresAt, second.ExpiresAt
	first.ExpiresAt, second.ExpiresAt = nil, nil
	if first != second {
		t.Fatalf("changing TTL changed non-expiry fields: first=%+v second=%+v", first, second)
	}
	if firstExpiry.Sub(first.CreatedAt) != time.Second || secondExpiry.Sub(second.CreatedAt) != 120*time.Second {
		t.Fatalf("unexpected expiries: first=%v second=%v", firstExpiry, secondExpiry)
	}
}

func TestHTTPAcceptedShowIDsRoundTripThroughCreateGetAndReserve(t *testing.T) {
	for index, id := range []string{"show-1", "演出一", "show%one", "show?one", "show#one", "show~._-one"} {
		t.Run(id, func(t *testing.T) {
			service := tickets.NewService(nil, time.Minute)
			handler := New(service)
			request(t, handler, http.MethodPost, "/v1/shows", map[string]any{
				"id": id, "name": "可寻址场次", "starts_at": time.Now().UTC().Add(time.Hour),
				"tiers": []map[string]any{{"name": "A", "capacity": 1}},
			}, http.StatusCreated, nil)
			var show tickets.ShowSnapshot
			request(t, handler, http.MethodGet, "/v1/shows/"+url.PathEscape(id), nil, http.StatusOK, &show)
			if show.ID != id {
				t.Fatalf("GET ID=%q, want %q", show.ID, id)
			}
			var order tickets.Order
			request(t, handler, http.MethodPost, "/v1/orders", map[string]any{
				"request_id": fmt.Sprintf("reserve-%d", index), "show_id": id, "tier": "A", "customer_id": "u1", "quantity": 1,
			}, http.StatusCreated, &order)
			if order.ShowID != id || order.Status != tickets.StatusHeld {
				t.Fatalf("reserve did not address created show: %+v", order)
			}
		})
	}
}

func TestHTTPRejectedShowIDsHaveNoStateSideEffect(t *testing.T) {
	service := tickets.NewService(nil, time.Minute)
	handler := New(service)
	for _, id := range []string{"", " ", "concert/one", ".", "..", " concert", "concert ", `concert\one`, "concert\x00one"} {
		request(t, handler, http.MethodPost, "/v1/shows", map[string]any{
			"id": id, "name": "无效场次", "starts_at": time.Now().UTC().Add(time.Hour),
			"tiers": []map[string]any{{"name": "A", "capacity": 1}},
		}, http.StatusBadRequest, nil)
		if _, err := service.GetShow(id); err == nil {
			t.Fatalf("rejected ID %q was inserted", id)
		}
	}
	request(t, handler, http.MethodPost, "/v1/shows", map[string]any{
		"id": "valid-after-rejections", "name": "有效场次", "starts_at": time.Now().UTC().Add(time.Hour),
		"tiers": []map[string]any{{"name": "A", "capacity": 1}},
	}, http.StatusCreated, nil)
}

func TestHTTPStructuralIdempotencyCollisionDoesNotMutate(t *testing.T) {
	service := tickets.NewService(nil, time.Minute)
	handler := New(service)
	request(t, handler, http.MethodPost, "/v1/shows", map[string]any{
		"id": "show-safe", "name": "碰撞测试", "starts_at": time.Now().UTC().Add(time.Hour),
		"tiers": []map[string]any{{"name": "A\x00B", "capacity": 1}, {"name": "A", "capacity": 1}},
	}, http.StatusCreated, nil)
	var first tickets.Order
	request(t, handler, http.MethodPost, "/v1/orders", map[string]any{
		"request_id": "shared", "show_id": "show-safe", "tier": "A\x00B", "customer_id": "C", "quantity": 1,
	}, http.StatusCreated, &first)
	request(t, handler, http.MethodPost, "/v1/orders", map[string]any{
		"request_id": "shared", "show_id": "show-safe", "tier": "A", "customer_id": "B\x00C", "quantity": 1,
	}, http.StatusConflict, nil)
	var after tickets.ShowSnapshot
	request(t, handler, http.MethodGet, "/v1/shows/show-safe", nil, http.StatusOK, &after)
	if len(after.Tiers) != 2 || after.Tiers[0].Name != "A" || after.Tiers[0].Available != 1 || after.Tiers[1].Name != "A\x00B" || after.Tiers[1].Available != 0 {
		t.Fatalf("collision changed inventory: %+v", after.Tiers)
	}
	var next tickets.Order
	request(t, handler, http.MethodPost, "/v1/orders", map[string]any{
		"request_id": "next", "show_id": "show-safe", "tier": "A", "customer_id": "B\x00C", "quantity": 1,
	}, http.StatusCreated, &next)
	if first.ID != "ord-00000001" || next.ID != "ord-00000002" {
		t.Fatalf("collision changed order sequence: first=%s next=%s", first.ID, next.ID)
	}
}

func reservationHandler(t *testing.T, clock fixedClock, defaultTTL time.Duration) http.Handler {
	t.Helper()
	service := tickets.NewService(clock, defaultTTL)
	handler := New(service)
	request(t, handler, http.MethodPost, "/v1/shows", map[string]any{
		"id": "concert", "name": "演唱会", "starts_at": clock.Now().Add(time.Hour),
		"tiers": []map[string]any{{"name": "A", "capacity": 1}},
	}, http.StatusCreated, nil)
	return handler
}

func reservationBody(requestID string, ttl any, includeTTL bool) map[string]any {
	body := map[string]any{
		"request_id": requestID, "show_id": "concert", "tier": "A", "customer_id": "u1", "quantity": 1,
	}
	if includeTTL {
		body["ttl_seconds"] = ttl
	}
	return body
}

func request(t *testing.T, handler http.Handler, method, path string, body any, wantStatus int, target any) {
	t.Helper()
	var encoded []byte
	if body != nil {
		var err error
		encoded, err = json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(encoded))
	req.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, req)
	if response.Code != wantStatus {
		t.Fatalf("%s %s status=%d want=%d body=%s", method, path, response.Code, wantStatus, response.Body.String())
	}
	if target != nil {
		if err := json.Unmarshal(response.Body.Bytes(), target); err != nil {
			t.Fatal(err)
		}
	}
}

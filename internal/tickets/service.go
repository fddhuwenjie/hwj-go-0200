package tickets

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

var (
	ErrInvalid          = errors.New("invalid request")
	ErrNotFound         = errors.New("not found")
	ErrConflict         = errors.New("conflict")
	ErrInvalidState     = errors.New("invalid order state")
	ErrIdempotencyReuse = errors.New("idempotency key reused with different request")
)

type Clock interface {
	Now() time.Time
}

type realClock struct{}

func (realClock) Now() time.Time { return time.Now().UTC() }

type TierConfig struct {
	Name     string `json:"name"`
	Capacity int    `json:"capacity"`
}

type ShowConfig struct {
	ID     string       `json:"id"`
	Name   string       `json:"name"`
	Starts time.Time    `json:"starts_at"`
	Tiers  []TierConfig `json:"tiers"`
}

type TierSnapshot struct {
	Name      string `json:"name"`
	Capacity  int    `json:"capacity"`
	Available int    `json:"available"`
}

type ShowSnapshot struct {
	ID     string         `json:"id"`
	Name   string         `json:"name"`
	Starts time.Time      `json:"starts_at"`
	Tiers  []TierSnapshot `json:"tiers"`
}

type OrderStatus string

const (
	StatusWaiting   OrderStatus = "waiting"
	StatusHeld      OrderStatus = "held"
	StatusConfirmed OrderStatus = "confirmed"
	StatusCancelled OrderStatus = "cancelled"
	StatusExpired   OrderStatus = "expired"
)

type Order struct {
	ID         string      `json:"id"`
	ShowID     string      `json:"show_id"`
	Tier       string      `json:"tier"`
	CustomerID string      `json:"customer_id"`
	Quantity   int         `json:"quantity"`
	Status     OrderStatus `json:"status"`
	CreatedAt  time.Time   `json:"created_at"`
	UpdatedAt  time.Time   `json:"updated_at"`
	ExpiresAt  *time.Time  `json:"expires_at,omitempty"`
}

type ReserveRequest struct {
	RequestID  string
	ShowID     string
	Tier       string
	CustomerID string
	Quantity   int
	HoldTTL    *time.Duration
}

type tierState struct {
	capacity  int
	available int
	waiting   []string
}

type showState struct {
	id     string
	name   string
	starts time.Time
	tiers  map[string]*tierState
}

type orderState struct {
	order   Order
	holdTTL time.Duration
}

type idempotencyRecord struct {
	operation   string
	fingerprint idempotencyFingerprint
	orderID     string
}

type idempotencyFingerprint [sha256.Size]byte

type reserveFingerprint struct {
	Operation    string `json:"operation"`
	ShowID       string `json:"show_id"`
	Tier         string `json:"tier"`
	CustomerID   string `json:"customer_id"`
	Quantity     int    `json:"quantity"`
	HoldTTLNanos int64  `json:"hold_ttl_nanos"`
}

type transitionFingerprint struct {
	Operation string `json:"operation"`
	OrderID   string `json:"order_id"`
}

type Service struct {
	mu             sync.Mutex
	clock          Clock
	defaultHoldTTL time.Duration
	nextID         uint64
	shows          map[string]*showState
	orders         map[string]*orderState
	requests       map[string]idempotencyRecord
}

func NewService(clock Clock, defaultHoldTTL time.Duration) *Service {
	if clock == nil {
		clock = realClock{}
	}
	if defaultHoldTTL <= 0 {
		defaultHoldTTL = 2 * time.Minute
	}
	return &Service{
		clock:          clock,
		defaultHoldTTL: defaultHoldTTL,
		shows:          make(map[string]*showState),
		orders:         make(map[string]*orderState),
		requests:       make(map[string]idempotencyRecord),
	}
}

func (s *Service) CreateShow(config ShowConfig) (ShowSnapshot, error) {
	if err := validateShowID(config.ID); err != nil {
		return ShowSnapshot{}, err
	}
	if config.Name == "" || config.Starts.IsZero() || len(config.Tiers) == 0 {
		return ShowSnapshot{}, fmt.Errorf("%w: show id, name, start time and tiers are required", ErrInvalid)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.shows[config.ID]; exists {
		return ShowSnapshot{}, fmt.Errorf("%w: show already exists", ErrConflict)
	}
	show := &showState{id: config.ID, name: config.Name, starts: config.Starts.UTC(), tiers: make(map[string]*tierState)}
	for _, tier := range config.Tiers {
		if tier.Name == "" || tier.Capacity <= 0 {
			return ShowSnapshot{}, fmt.Errorf("%w: tier name and positive capacity are required", ErrInvalid)
		}
		if _, exists := show.tiers[tier.Name]; exists {
			return ShowSnapshot{}, fmt.Errorf("%w: duplicate tier %q", ErrInvalid, tier.Name)
		}
		show.tiers[tier.Name] = &tierState{capacity: tier.Capacity, available: tier.Capacity}
	}
	s.shows[show.id] = show
	return snapshotShow(show), nil
}

func (s *Service) GetShow(showID string) (ShowSnapshot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sweepLocked(s.clock.Now().UTC())
	show, ok := s.shows[showID]
	if !ok {
		return ShowSnapshot{}, ErrNotFound
	}
	return snapshotShow(show), nil
}

func (s *Service) Reserve(req ReserveRequest) (Order, error) {
	if req.RequestID == "" || req.ShowID == "" || req.Tier == "" || req.CustomerID == "" || req.Quantity <= 0 {
		return Order{}, fmt.Errorf("%w: request_id, show_id, tier, customer_id and positive quantity are required", ErrInvalid)
	}
	holdTTL := s.defaultHoldTTL
	if req.HoldTTL != nil {
		if *req.HoldTTL <= 0 {
			return Order{}, fmt.Errorf("%w: hold TTL must be positive", ErrInvalid)
		}
		holdTTL = *req.HoldTTL
	}
	fingerprint := structuralFingerprint(reserveFingerprint{
		Operation: "reserve", ShowID: req.ShowID, Tier: req.Tier,
		CustomerID: req.CustomerID, Quantity: req.Quantity, HoldTTLNanos: int64(holdTTL),
	})

	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.clock.Now().UTC()
	s.sweepLocked(now)
	if order, handled, err := s.replayLocked(req.RequestID, "reserve", fingerprint); handled {
		return order, err
	}
	show, ok := s.shows[req.ShowID]
	if !ok {
		return Order{}, fmt.Errorf("%w: show", ErrNotFound)
	}
	tier, ok := show.tiers[req.Tier]
	if !ok {
		return Order{}, fmt.Errorf("%w: tier", ErrNotFound)
	}
	if req.Quantity > tier.capacity {
		return Order{}, fmt.Errorf("%w: quantity exceeds tier capacity", ErrInvalid)
	}

	s.nextID++
	id := fmt.Sprintf("ord-%08d", s.nextID)
	state := &orderState{order: Order{
		ID: id, ShowID: req.ShowID, Tier: req.Tier, CustomerID: req.CustomerID,
		Quantity: req.Quantity, CreatedAt: now, UpdatedAt: now,
	}, holdTTL: holdTTL}
	if len(tier.waiting) == 0 && tier.available >= req.Quantity {
		tier.available -= req.Quantity
		state.order.Status = StatusHeld
		expires := now.Add(holdTTL)
		state.order.ExpiresAt = &expires
	} else {
		state.order.Status = StatusWaiting
		tier.waiting = append(tier.waiting, id)
	}
	s.orders[id] = state
	s.requests[req.RequestID] = idempotencyRecord{operation: "reserve", fingerprint: fingerprint, orderID: id}
	return cloneOrder(state.order), nil
}

func (s *Service) Confirm(orderID, requestID string) (Order, error) {
	return s.transition(orderID, requestID, "confirm", func(state *orderState, tier *tierState, now time.Time) error {
		if state.order.Status != StatusHeld {
			return fmt.Errorf("%w: only held orders can be confirmed", ErrInvalidState)
		}
		tier.available += state.order.Quantity
		state.order.Status = StatusConfirmed
		state.order.UpdatedAt = now
		state.order.ExpiresAt = nil
		return nil
	})
}

func (s *Service) Cancel(orderID, requestID string) (Order, error) {
	return s.transition(orderID, requestID, "cancel", func(state *orderState, tier *tierState, now time.Time) error {
		switch state.order.Status {
		case StatusHeld, StatusConfirmed:
			tier.available += state.order.Quantity
		case StatusWaiting:
		case StatusCancelled:
			return nil
		default:
			return fmt.Errorf("%w: expired orders cannot be cancelled", ErrInvalidState)
		}
		state.order.Status = StatusCancelled
		state.order.UpdatedAt = now
		state.order.ExpiresAt = nil
		return nil
	})
}

func (s *Service) transition(orderID, requestID, operation string, apply func(*orderState, *tierState, time.Time) error) (Order, error) {
	if orderID == "" || requestID == "" {
		return Order{}, fmt.Errorf("%w: order id and request id are required", ErrInvalid)
	}
	fingerprint := structuralFingerprint(transitionFingerprint{Operation: operation, OrderID: orderID})
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.clock.Now().UTC()
	s.sweepLocked(now)
	if order, handled, err := s.replayLocked(requestID, operation, fingerprint); handled {
		return order, err
	}
	state, ok := s.orders[orderID]
	if !ok {
		return Order{}, ErrNotFound
	}
	tier := s.shows[state.order.ShowID].tiers[state.order.Tier]
	if err := apply(state, tier, now); err != nil {
		return Order{}, err
	}
	s.promoteLocked(state.order.ShowID, state.order.Tier, now)
	s.requests[requestID] = idempotencyRecord{operation: operation, fingerprint: fingerprint, orderID: orderID}
	return cloneOrder(state.order), nil
}

func (s *Service) GetOrder(orderID string) (Order, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sweepLocked(s.clock.Now().UTC())
	state, ok := s.orders[orderID]
	if !ok {
		return Order{}, ErrNotFound
	}
	return cloneOrder(state.order), nil
}

func (s *Service) SweepExpired() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sweepLocked(s.clock.Now().UTC())
}

func (s *Service) replayLocked(requestID, operation string, fingerprint idempotencyFingerprint) (Order, bool, error) {
	record, ok := s.requests[requestID]
	if !ok {
		return Order{}, false, nil
	}
	if record.operation != operation || record.fingerprint != fingerprint {
		return Order{}, true, ErrIdempotencyReuse
	}
	return cloneOrder(s.orders[record.orderID].order), true, nil
}

func structuralFingerprint(value any) idempotencyFingerprint {
	encoded, err := json.Marshal(value)
	if err != nil {
		panic(fmt.Sprintf("encode internal idempotency fingerprint: %v", err))
	}
	return sha256.Sum256(encoded)
}

func validateShowID(id string) error {
	if id == "" || id != strings.TrimSpace(id) || id == "." || id == ".." || !utf8.ValidString(id) {
		return fmt.Errorf("%w: show id must be a safe URL path segment", ErrInvalid)
	}
	for _, char := range id {
		if char == '/' || char == '\\' || unicode.IsControl(char) || unicode.IsSpace(char) {
			return fmt.Errorf("%w: show id must be a safe URL path segment", ErrInvalid)
		}
	}
	escaped := url.PathEscape(id)
	roundTrip, err := url.PathUnescape(escaped)
	if err != nil || roundTrip != id || strings.Contains(escaped, "/") {
		return fmt.Errorf("%w: show id must be a safe URL path segment", ErrInvalid)
	}
	return nil
}

func (s *Service) sweepLocked(now time.Time) int {
	expired := 0
	affected := make(map[string]map[string]struct{})
	for _, state := range s.orders {
		if state.order.Status != StatusHeld || state.order.ExpiresAt == nil || now.Before(*state.order.ExpiresAt) {
			continue
		}
		state.order.Status = StatusExpired
		state.order.UpdatedAt = now
		state.order.ExpiresAt = nil
		tier := s.shows[state.order.ShowID].tiers[state.order.Tier]
		tier.available += state.order.Quantity
		if affected[state.order.ShowID] == nil {
			affected[state.order.ShowID] = make(map[string]struct{})
		}
		affected[state.order.ShowID][state.order.Tier] = struct{}{}
		expired++
	}
	for showID, tiers := range affected {
		for tierName := range tiers {
			s.promoteLocked(showID, tierName, now)
		}
	}
	return expired
}

func (s *Service) promoteLocked(showID, tierName string, now time.Time) {
	tier := s.shows[showID].tiers[tierName]
	for len(tier.waiting) > 0 {
		id := tier.waiting[0]
		state := s.orders[id]
		if state.order.Status != StatusWaiting {
			tier.waiting = tier.waiting[1:]
			continue
		}
		if state.order.Quantity > tier.available {
			return
		}
		tier.waiting = tier.waiting[1:]
		tier.available -= state.order.Quantity
		state.order.Status = StatusHeld
		state.order.UpdatedAt = now
		expires := now.Add(state.holdTTL)
		state.order.ExpiresAt = &expires
	}
}

func snapshotShow(show *showState) ShowSnapshot {
	tiers := make([]TierSnapshot, 0, len(show.tiers))
	for name, tier := range show.tiers {
		tiers = append(tiers, TierSnapshot{Name: name, Capacity: tier.capacity, Available: tier.available})
	}
	sort.Slice(tiers, func(i, j int) bool { return tiers[i].Name < tiers[j].Name })
	return ShowSnapshot{ID: show.id, Name: show.name, Starts: show.starts, Tiers: tiers}
}

func cloneOrder(order Order) Order {
	if order.ExpiresAt != nil {
		expires := *order.ExpiresAt
		order.ExpiresAt = &expires
	}
	return order
}

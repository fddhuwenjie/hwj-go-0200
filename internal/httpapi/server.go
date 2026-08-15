package httpapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"example.com/ticketwait/internal/tickets"
)

type API struct {
	service *tickets.Service
}

const maxTTLSeconds int64 = int64(time.Duration(1<<63-1) / time.Second)

type optionalTTLSeconds struct {
	value   int64
	present bool
}

func (value *optionalTTLSeconds) UnmarshalJSON(data []byte) error {
	value.present = true
	if string(data) == "null" {
		return errors.New("ttl_seconds must be an integer")
	}
	if err := json.Unmarshal(data, &value.value); err != nil {
		return fmt.Errorf("ttl_seconds must be an integer: %w", err)
	}
	return nil
}

func New(service *tickets.Service) http.Handler {
	api := &API{service: service}
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", method(http.MethodGet, api.health))
	mux.HandleFunc("/v1/shows", method(http.MethodPost, api.createShow))
	mux.HandleFunc("/v1/shows/", method(http.MethodGet, api.getShow))
	mux.HandleFunc("/v1/orders", method(http.MethodPost, api.reserve))
	mux.HandleFunc("/v1/orders/", api.orderRoutes)
	mux.HandleFunc("/v1/maintenance/sweep", method(http.MethodPost, api.sweep))
	return mux
}

func (a *API) health(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (a *API) createShow(w http.ResponseWriter, r *http.Request) {
	var input struct {
		ID       string               `json:"id"`
		Name     string               `json:"name"`
		StartsAt time.Time            `json:"starts_at"`
		Tiers    []tickets.TierConfig `json:"tiers"`
	}
	if !decode(w, r, &input) {
		return
	}
	show, err := a.service.CreateShow(tickets.ShowConfig{ID: input.ID, Name: input.Name, Starts: input.StartsAt, Tiers: input.Tiers})
	respond(w, show, err, http.StatusCreated)
}

func (a *API) getShow(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/v1/shows/")
	if id == "" || strings.Contains(id, "/") {
		writeError(w, http.StatusNotFound, "show not found")
		return
	}
	show, err := a.service.GetShow(id)
	respond(w, show, err, http.StatusOK)
}

func (a *API) reserve(w http.ResponseWriter, r *http.Request) {
	var input struct {
		RequestID  string             `json:"request_id"`
		ShowID     string             `json:"show_id"`
		Tier       string             `json:"tier"`
		CustomerID string             `json:"customer_id"`
		Quantity   int                `json:"quantity"`
		TTLSeconds optionalTTLSeconds `json:"ttl_seconds"`
	}
	if !decode(w, r, &input) {
		return
	}
	var holdTTL *time.Duration
	if input.TTLSeconds.present {
		if input.TTLSeconds.value <= 0 || input.TTLSeconds.value > maxTTLSeconds {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("ttl_seconds must be between 1 and %d", maxTTLSeconds))
			return
		}
		ttl := time.Duration(input.TTLSeconds.value) * time.Second
		holdTTL = &ttl
	}
	order, err := a.service.Reserve(tickets.ReserveRequest{
		RequestID: input.RequestID, ShowID: input.ShowID, Tier: input.Tier,
		CustomerID: input.CustomerID, Quantity: input.Quantity, HoldTTL: holdTTL,
	})
	respond(w, order, err, http.StatusCreated)
}

func (a *API) confirm(w http.ResponseWriter, r *http.Request, orderID string) {
	requestID, ok := requestID(w, r)
	if !ok {
		return
	}
	order, err := a.service.Confirm(orderID, requestID)
	respond(w, order, err, http.StatusOK)
}

func (a *API) cancel(w http.ResponseWriter, r *http.Request, orderID string) {
	requestID, ok := requestID(w, r)
	if !ok {
		return
	}
	order, err := a.service.Cancel(orderID, requestID)
	respond(w, order, err, http.StatusOK)
}

func (a *API) orderRoutes(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.Trim(strings.TrimPrefix(r.URL.Path, "/v1/orders/"), "/"), "/")
	if len(parts) == 1 && parts[0] != "" && r.Method == http.MethodGet {
		order, err := a.service.GetOrder(parts[0])
		respond(w, order, err, http.StatusOK)
		return
	}
	if len(parts) == 2 && parts[0] != "" && r.Method == http.MethodPost {
		switch parts[1] {
		case "confirm":
			a.confirm(w, r, parts[0])
			return
		case "cancel":
			a.cancel(w, r, parts[0])
			return
		}
	}
	if (len(parts) == 1 && r.Method != http.MethodGet) || (len(parts) == 2 && r.Method != http.MethodPost) {
		w.Header().Set("Allow", allowedMethod(parts))
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	writeError(w, http.StatusNotFound, "order route not found")
}

func allowedMethod(parts []string) string {
	if len(parts) == 1 {
		return http.MethodGet
	}
	return http.MethodPost
}

func method(expected string, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != expected {
			w.Header().Set("Allow", expected)
			writeError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		next(w, r)
	}
}

func (a *API) sweep(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]int{"expired": a.service.SweepExpired()})
}

func requestID(w http.ResponseWriter, r *http.Request) (string, bool) {
	var input struct {
		RequestID string `json:"request_id"`
	}
	if !decode(w, r, &input) {
		return "", false
	}
	if strings.TrimSpace(input.RequestID) == "" {
		writeError(w, http.StatusBadRequest, "request_id is required")
		return "", false
	}
	return input.RequestID, true
}

func decode(w http.ResponseWriter, r *http.Request, target any) bool {
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return false
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		writeError(w, http.StatusBadRequest, "request body must contain one JSON value")
		return false
	}
	return true
}

func respond(w http.ResponseWriter, value any, err error, success int) {
	if err == nil {
		writeJSON(w, success, value)
		return
	}
	status := http.StatusInternalServerError
	switch {
	case errors.Is(err, tickets.ErrInvalid):
		status = http.StatusBadRequest
	case errors.Is(err, tickets.ErrNotFound):
		status = http.StatusNotFound
	case errors.Is(err, tickets.ErrConflict), errors.Is(err, tickets.ErrInvalidState), errors.Is(err, tickets.ErrIdempotencyReuse):
		status = http.StatusConflict
	}
	writeError(w, status, err.Error())
}

func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{"error": message})
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

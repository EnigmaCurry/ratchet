package matrix

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"strings"
)

const (
	// maxTransactionBytes bounds one homeserver transaction body. Homeservers
	// batch at most a few hundred events of up to 64 KiB each.
	maxTransactionBytes = 8 << 20
	// maxTransactionEvents bounds the number of events accepted in one batch.
	maxTransactionEvents = 1000
	// maxConcurrentTransactions limits simultaneous in-flight transaction calls.
	maxConcurrentTransactions = 4
)

// Event is a room event pushed by the homeserver.
type Event struct {
	ID        string          `json:"event_id"`
	Type      string          `json:"type"`
	RoomID    string          `json:"room_id"`
	Sender    string          `json:"sender"`
	StateKey  *string         `json:"state_key,omitempty"`
	Timestamp int64           `json:"origin_server_ts"`
	Content   json.RawMessage `json:"content"`
}

// EventSink receives the homeserver's transactions. An error makes the
// homeserver retry the whole transaction, and holds up every later one, so it
// must be returned only for temporary faults.
type EventSink interface {
	HandleTransaction(ctx context.Context, txnID string, events []Event) error
}

// NewAppserviceHandler serves the application service API
// (/_matrix/app/v1/...), authenticated by the homeserver's token. A nil sink
// acknowledges and discards events.
func NewAppserviceHandler(hsToken string, sink EventSink) http.Handler {
	mux := http.NewServeMux()
	txnSem := make(chan struct{}, maxConcurrentTransactions)
	mux.HandleFunc("PUT /_matrix/app/v1/transactions/{txnID}", func(w http.ResponseWriter, r *http.Request) {
		select {
		case txnSem <- struct{}{}:
			defer func() { <-txnSem }()
		case <-r.Context().Done():
			writeMatrixError(w, http.StatusServiceUnavailable, "M_UNKNOWN", "request cancelled")
			return
		}
		var txn struct {
			Events []Event `json:"events"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxTransactionBytes)).Decode(&txn); err != nil {
			var tooBig *http.MaxBytesError
			if errors.As(err, &tooBig) {
				writeMatrixError(w, http.StatusRequestEntityTooLarge, "M_TOO_LARGE", "transaction too large")
				return
			}
			writeMatrixError(w, http.StatusBadRequest, "M_NOT_JSON", "invalid transaction body")
			return
		}
		if len(txn.Events) > maxTransactionEvents {
			writeMatrixError(w, http.StatusRequestEntityTooLarge, "M_TOO_LARGE", "too many events in transaction")
			return
		}
		if sink != nil {
			if err := sink.HandleTransaction(r.Context(), r.PathValue("txnID"), txn.Events); err != nil {
				log.Printf("ratchet [WARN] matrix: transaction deferred: %v", err)
				writeMatrixError(w, http.StatusServiceUnavailable, "M_UNKNOWN", "temporary failure; retry later")
				return
			}
		}
		writeMatrixJSON(w, http.StatusOK, struct{}{})
	})
	mux.HandleFunc("POST /_matrix/app/v1/ping", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, http.MaxBytesReader(w, r.Body, 64<<10))
		writeMatrixJSON(w, http.StatusOK, struct{}{})
	})
	// Ghosts and rooms are created in advance, never on demand.
	notFound := func(w http.ResponseWriter, _ *http.Request) {
		writeMatrixError(w, http.StatusNotFound, "M_NOT_FOUND", "not found")
	}
	mux.HandleFunc("GET /_matrix/app/v1/users/{userID}", notFound)
	mux.HandleFunc("GET /_matrix/app/v1/rooms/{roomAlias}", notFound)
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		writeMatrixError(w, http.StatusNotFound, "M_UNRECOGNIZED", "unrecognized request")
	})

	want := sha256.Sum256([]byte(hsToken))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		scheme, token, _ := strings.Cut(r.Header.Get("Authorization"), " ")
		if !strings.EqualFold(scheme, "Bearer") || token == "" {
			writeMatrixError(w, http.StatusUnauthorized, "M_UNAUTHORIZED", "missing homeserver token")
			return
		}
		got := sha256.Sum256([]byte(token))
		if hsToken == "" || subtle.ConstantTimeCompare(got[:], want[:]) != 1 {
			writeMatrixError(w, http.StatusForbidden, "M_FORBIDDEN", "bad homeserver token")
			return
		}
		mux.ServeHTTP(w, r)
	})
}

func writeMatrixJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeMatrixError(w http.ResponseWriter, status int, code, msg string) {
	writeMatrixJSON(w, status, map[string]string{"errcode": code, "error": msg})
}

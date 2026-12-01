// Package memoryapi serves /api/memory — the memory plugin's saved
// configuration, connection test, and explicit runtime updates.
//
// Handlers only translate HTTP: the memory manager owns probing,
// installation, persistence, and the owned process.
package memoryapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/radch-ai/ava/backend/apitypes"
	"github.com/radch-ai/ava/backend/internal/api"
	"github.com/radch-ai/ava/backend/internal/memory"
)

const maxBody = 1 << 20

// longOperationDeadline covers the work the memory manager may do
// inside one request: the operation budget (45m: install 20m + one
// startup 10m + rollback headroom) plus a minute of slack. It stays
// below the browser's own per-operation ceiling, so the client outlives
// any in-budget operation; the handler extends only this request's
// write deadline — the server-wide 15s WriteTimeout stays untouched.
const longOperationDeadline = 46 * time.Minute

// extendWriteDeadline lifts the response write deadline for one
// request. A writer that cannot support it (test recorders) is fine:
// there is no real socket to time out.
func extendWriteDeadline(w http.ResponseWriter) {
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(longOperationDeadline))
}

// Service is the manager surface the routes need.
type Service interface {
	Snapshot(context.Context) (apitypes.GetMemoryResponse, error)
	Test(context.Context, apitypes.PutMemoryRequest) apitypes.MemoryTestResult
	Save(context.Context, apitypes.PutMemoryRequest) (apitypes.GetMemoryResponse, error)
	CheckUpdates(context.Context) (apitypes.MemoryUpdateCheckResponse, error)
	ApplyUpdate(context.Context) (apitypes.MemoryUpdateResponse, error)
	DeleteAPIKey(context.Context) error
}

// Get answers the saved snapshot. It never probes or starts anything.
func Get(s Service) api.Handler {
	return func(w http.ResponseWriter, r *http.Request) error {
		out, err := s.Snapshot(r.Context())
		if err != nil {
			_ = api.WriteError(w, http.StatusInternalServerError, "Failed to load memory configuration")
			return err
		}
		return api.WriteJSON(w, http.StatusOK, out)
	}
}

// Test tests the draft. A connection failure is a result, not an HTTP
// error; the page renders it inline.
func Test(s Service) api.Handler {
	return func(w http.ResponseWriter, r *http.Request) error {
		req, err := decodePut(w, r)
		if err != nil {
			return api.WriteError(w, http.StatusBadRequest, err.Error())
		}
		extendWriteDeadline(w)
		return api.WriteJSON(w, http.StatusOK, s.Test(r.Context(), req))
	}
}

// Put saves the draft. An enabled save is connection-tested again by
// the manager; a failure leaves the previous configuration intact.
func Put(s Service) api.Handler {
	return func(w http.ResponseWriter, r *http.Request) error {
		req, err := decodePut(w, r)
		if err != nil {
			return api.WriteError(w, http.StatusBadRequest, err.Error())
		}
		extendWriteDeadline(w)
		out, err := s.Save(r.Context(), req)
		if err != nil {
			return writeMemoryError(w, "Failed to save memory configuration", err)
		}
		return api.WriteJSON(w, http.StatusOK, out)
	}
}

// CheckUpdates checks the saved ava-provisioned installation only.
func CheckUpdates(s Service) api.Handler {
	return func(w http.ResponseWriter, r *http.Request) error {
		out, err := s.CheckUpdates(r.Context())
		if err != nil {
			return writeMemoryError(w, "Failed to check for updates", err)
		}
		return api.WriteJSON(w, http.StatusOK, out)
	}
}

// ApplyUpdate performs the explicit upgrade and its post-update check.
func ApplyUpdate(s Service) api.Handler {
	return func(w http.ResponseWriter, r *http.Request) error {
		extendWriteDeadline(w)
		out, err := s.ApplyUpdate(r.Context())
		if err != nil {
			return writeMemoryError(w, "Failed to update the runtime", err)
		}
		return api.WriteJSON(w, http.StatusOK, out)
	}
}

// writeMemoryError separates refusals the caller can act on (400,
// their text) from internal failures (500, fixed text, with the real
// error returned for the log).
func writeMemoryError(w http.ResponseWriter, internalMsg string, err error) error {
	if memory.IsStateError(err) {
		return api.WriteError(w, http.StatusBadRequest, err.Error())
	}
	_ = api.WriteError(w, http.StatusInternalServerError, internalMsg)
	return err
}

// DeleteAPIKey removes the stored external key. No connection test
// runs: removal must work while the server is unreachable.
func DeleteAPIKey(s Service) api.Handler {
	return func(w http.ResponseWriter, r *http.Request) error {
		if err := s.DeleteAPIKey(r.Context()); err != nil {
			return writeMemoryError(w, "Failed to remove the stored API key", err)
		}
		w.WriteHeader(http.StatusNoContent)
		return nil
	}
}

func decodePut(w http.ResponseWriter, r *http.Request) (apitypes.PutMemoryRequest, error) {
	var req apitypes.PutMemoryRequest
	r.Body = http.MaxBytesReader(w, r.Body, maxBody)
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(&req); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			return req, errors.New("request body is too large")
		}
		return req, errors.New("invalid request body")
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return req, errors.New("request body must contain one JSON object")
	}
	return req, nil
}

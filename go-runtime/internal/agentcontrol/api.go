package agentcontrol

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/agentlink"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/rawcapture"
)

const (
	minimumControlTokenBytes = 32
	coreConnectionHeader     = "X-MDD-Agent-Core-Connection"
)

type API struct {
	controller       *Controller
	topology         TopologyProvider
	rawModes         RawModeController
	tokenHash        [sha256.Size]byte
	operationTimeout time.Duration
	mux              *http.ServeMux
}

type TopologyProvider interface {
	Topology() agentlink.TopologySnapshot
}

type RawModeController interface {
	RawModeSnapshot() (rawcapture.Snapshot, error)
	SetRawMode(rawcapture.Pair, bool) error
}

func NewAPI(controller *Controller, token string, operationTimeout time.Duration, topology TopologyProvider) (*API, error) {
	if controller == nil || len(token) < minimumControlTokenBytes || operationTimeout <= 0 {
		return nil, errors.New("invalid Agent control API configuration")
	}
	api := &API{
		controller: controller, topology: topology, tokenHash: sha256.Sum256([]byte(token)),
		operationTimeout: operationTimeout, mux: http.NewServeMux(),
	}
	api.rawModes, _ = topology.(RawModeController)
	api.mux.HandleFunc("GET /healthz", api.health)
	api.mux.HandleFunc("GET /v1/status", api.authorized(api.status))
	api.mux.HandleFunc("GET /v1/topology", api.authorized(api.currentTopology))
	api.mux.HandleFunc("POST /v1/runtime/start", api.authorized(api.start))
	api.mux.HandleFunc("POST /v1/runtime/stop", api.authorized(api.stop))
	api.mux.HandleFunc("POST /v1/readers/rescan", api.authorized(api.rescanReaders))
	api.mux.HandleFunc("GET /v1/data-guard", api.authorized(api.dataGuardStatus))
	api.mux.HandleFunc("POST /v1/data-guard/reconcile", api.authorized(api.dataGuardReconcile))
	api.mux.HandleFunc("GET /v1/raw-modes", api.authorized(api.rawModeList))
	api.mux.HandleFunc("PUT /v1/raw-modes/{equipmentID}", api.authorized(api.rawModeSet))
	return api, nil
}

func (api *API) rescanReaders(response http.ResponseWriter, request *http.Request) {
	ctx, cancel := context.WithTimeout(request.Context(), api.operationTimeout)
	defer cancel()
	err := api.controller.RescanReaders(ctx)
	switch {
	case err == nil:
		writeAPIJSON(response, http.StatusOK, map[string]any{"ok": true})
	case errors.Is(err, ErrRescanUnavailable):
		writeAPIError(response, http.StatusServiceUnavailable, "reader_rescan_unavailable")
	default:
		writeAPIError(response, http.StatusInternalServerError, "reader_rescan_failed")
	}
}

func (api *API) modemAttachmentIDs() []string {
	if api.topology == nil {
		return nil
	}
	runtime := api.controller.Status()
	if runtime.State != StateStarting && runtime.State != StateRunning && runtime.State != StateStopping {
		return nil
	}
	topology := api.topology.Topology()
	ids := make([]string, 0, len(topology.Modems))
	for _, modem := range topology.Modems {
		if strings.TrimSpace(modem.AttachmentID) != "" {
			ids = append(ids, modem.AttachmentID)
		}
	}
	return ids
}

func (api *API) dataGuardStatus(response http.ResponseWriter, request *http.Request) {
	ctx, cancel := context.WithTimeout(request.Context(), api.operationTimeout)
	defer cancel()
	status, err := api.controller.DataGuardStatus(ctx, api.modemAttachmentIDs())
	if err != nil {
		writeAPIJSON(response, http.StatusServiceUnavailable, map[string]any{
			"code": "data_guard_unavailable", "data_guard": status,
		})
		return
	}
	writeAPIJSON(response, http.StatusOK, status)
}

func (api *API) dataGuardReconcile(response http.ResponseWriter, request *http.Request) {
	ctx, cancel := context.WithTimeout(request.Context(), api.operationTimeout)
	defer cancel()
	status, err := api.controller.ReconcileDataGuard(ctx, api.modemAttachmentIDs())
	if err != nil {
		writeAPIJSON(response, http.StatusServiceUnavailable, map[string]any{
			"code": "data_guard_reconcile_failed", "data_guard": status,
		})
		return
	}
	writeAPIJSON(response, http.StatusOK, status)
}

func (api *API) rawModeList(response http.ResponseWriter, _ *http.Request) {
	if api.rawModes == nil {
		writeAPIError(response, http.StatusNotFound, "raw_mode_unavailable")
		return
	}
	snapshot, err := api.rawModes.RawModeSnapshot()
	if err != nil {
		writeAPIError(response, http.StatusInternalServerError, "raw_mode_unavailable")
		return
	}
	writeAPIJSON(response, http.StatusOK, snapshot)
}

func (api *API) rawModeSet(response http.ResponseWriter, request *http.Request) {
	if api.rawModes == nil {
		writeAPIError(response, http.StatusNotFound, "raw_mode_unavailable")
		return
	}
	request.Body = http.MaxBytesReader(response, request.Body, 4096)
	decoder := json.NewDecoder(request.Body)
	decoder.DisallowUnknownFields()
	var input struct {
		ICCID string `json:"iccid"`
		Mode  string `json:"mode"`
	}
	if decoder.Decode(&input) != nil || decoder.Decode(&struct{}{}) != io.EOF ||
		(input.Mode != "raw" && input.Mode != "adapted") {
		writeAPIError(response, http.StatusBadRequest, "invalid_raw_mode")
		return
	}
	pair := rawcapture.Pair{EquipmentID: request.PathValue("equipmentID"), CardID: input.ICCID}
	if err := api.rawModes.SetRawMode(pair, input.Mode == "raw"); err != nil {
		writeAPIError(response, http.StatusConflict, "raw_mode_conflict")
		return
	}
	snapshot, err := api.rawModes.RawModeSnapshot()
	if err != nil {
		writeAPIError(response, http.StatusInternalServerError, "raw_mode_unavailable")
		return
	}
	writeAPIJSON(response, http.StatusOK, snapshot)
}

func (api *API) currentTopology(response http.ResponseWriter, _ *http.Request) {
	if api.topology == nil {
		writeAPIError(response, http.StatusServiceUnavailable, "topology_unavailable")
		return
	}
	runtime := api.controller.Status()
	if runtime.State != StateStarting && runtime.State != StateRunning && runtime.State != StateStopping {
		writeAPIError(response, http.StatusServiceUnavailable, "topology_unavailable")
		return
	}
	topology := agentlink.NormalizeTopology(api.topology.Topology())
	if err := topology.Validate(); err != nil {
		// Validate returns fixed rule descriptions, never raw topology or credentials.
		writeAPIJSON(response, http.StatusInternalServerError, map[string]string{
			"code": "topology_invalid", "detail": err.Error(), "field": agentlink.TopologyValidationField(err),
		})
		return
	}
	writeAPIJSON(response, http.StatusOK, topology)
}

func (api *API) ServeHTTP(response http.ResponseWriter, request *http.Request) {
	api.mux.ServeHTTP(response, request)
}

func (api *API) authorized(next http.HandlerFunc) http.HandlerFunc {
	return func(response http.ResponseWriter, request *http.Request) {
		const prefix = "Bearer "
		header := request.Header.Get("Authorization")
		if !strings.HasPrefix(header, prefix) {
			writeAPIError(response, http.StatusUnauthorized, "unauthorized")
			return
		}
		presented := sha256.Sum256([]byte(strings.TrimPrefix(header, prefix)))
		if subtle.ConstantTimeCompare(presented[:], api.tokenHash[:]) != 1 {
			writeAPIError(response, http.StatusUnauthorized, "unauthorized")
			return
		}
		next(response, request)
	}
}

func (api *API) health(response http.ResponseWriter, _ *http.Request) {
	writeAPIJSON(response, http.StatusOK, map[string]string{
		"status": "ok", "component": "mdd-agent-control",
	})
}

func (api *API) status(response http.ResponseWriter, request *http.Request) {
	writeTransition(response, request, api.controller.Status(), nil)
}

func (api *API) start(response http.ResponseWriter, request *http.Request) {
	ctx, cancel := context.WithTimeout(request.Context(), api.operationTimeout)
	defer cancel()
	snapshot, err := api.controller.Start(ctx)
	writeTransition(response, request, snapshot, err)
}

func (api *API) stop(response http.ResponseWriter, request *http.Request) {
	ctx, cancel := context.WithTimeout(request.Context(), api.operationTimeout)
	defer cancel()
	snapshot, err := api.controller.Stop(ctx)
	writeTransition(response, request, snapshot, err)
}

func writeTransition(response http.ResponseWriter, request *http.Request, snapshot Snapshot, err error) {
	// Installed older clients strictly decode Snapshot, including transition results.
	if request.Header.Get(coreConnectionHeader) != "1" {
		snapshot.CoreConnection = nil
	}
	switch {
	case err == nil:
		writeAPIJSON(response, http.StatusOK, snapshot)
	case errors.Is(err, ErrConflict):
		writeAPIJSON(response, http.StatusConflict, map[string]any{
			"code": "runtime_conflict", "status": snapshot,
		})
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		writeAPIJSON(response, http.StatusGatewayTimeout, map[string]any{
			"code": "transition_timeout", "status": snapshot,
		})
	default:
		writeAPIJSON(response, http.StatusInternalServerError, map[string]any{
			"code": "transition_failed", "status": snapshot,
		})
	}
}

func writeAPIError(response http.ResponseWriter, status int, code string) {
	writeAPIJSON(response, status, map[string]string{"code": code})
}

func writeAPIJSON(response http.ResponseWriter, status int, value any) {
	response.Header().Set("Content-Type", "application/json")
	response.Header().Set("Cache-Control", "no-store")
	response.Header().Set("X-Content-Type-Options", "nosniff")
	response.WriteHeader(status)
	_ = json.NewEncoder(response).Encode(value)
}

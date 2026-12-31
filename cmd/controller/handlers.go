package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"sort"
	"strconv"
	"time"

	"github.com/bkaznowski/epochd/pkg/api"

	"github.com/prometheus/client_golang/prometheus/promhttp"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
)

func (c *controller) routes() *http.ServeMux {
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", promhttp.HandlerFor(c.met.registry, promhttp.HandlerOpts{}))
	mux.HandleFunc("GET /healthz", c.track("GET", "/healthz", handleHealthz))
	mux.HandleFunc("GET /resolve", c.track("GET", "/resolve", c.handleResolve))
	mux.HandleFunc("GET /timeshifts", c.track("GET", "/timeshifts", c.handleListTimeshifts))
	mux.HandleFunc("POST /timeshifts", c.track("POST", "/timeshifts", c.handleCreateTimeshift))
	mux.HandleFunc("GET /timeshifts/{id}", c.track("GET", "/timeshifts/{id}", c.handleGetTimeshift))
	mux.HandleFunc("GET /timeshifts/{id}/status", c.track("GET", "/timeshifts/{id}/status", c.handleTimeshiftStatus))
	mux.HandleFunc("PATCH /timeshifts/{id}", c.track("PATCH", "/timeshifts/{id}", c.handleUpdateTimeshift))
	mux.HandleFunc("DELETE /timeshifts/{id}", c.track("DELETE", "/timeshifts/{id}", c.handleDeleteTimeshift))
	return mux
}

// statusRecorder captures the HTTP status code written by a handler.
type statusRecorder struct {
	http.ResponseWriter
	code int
}

func (sr *statusRecorder) WriteHeader(code int) {
	if sr.code == 0 {
		sr.code = code
	}
	sr.ResponseWriter.WriteHeader(code)
}

func (sr *statusRecorder) statusCode() int {
	if sr.code == 0 {
		return http.StatusOK
	}
	return sr.code
}

// track wraps h, recording each request in the apiRequestsTotal counter and
// logging method, path, status, and duration.
func (c *controller) track(method, path string, h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sr := &statusRecorder{ResponseWriter: w}
		h(sr, r)
		code := sr.statusCode()
		c.met.apiRequestsTotal.WithLabelValues(method, path, strconv.Itoa(code)).Inc()
		c.log.Info("http",
			"method", method,
			"path", r.URL.Path,
			"status", code,
			"duration_ms", time.Since(start).Milliseconds())
	}
}

func handleHealthz(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (c *controller) handleListTimeshifts(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, api.ListTimeshiftsResponse{
		Timeshifts: c.listTimeshifts(),
	})
}

// maxRequestBody bounds how much of a request body the API will read. The
// requests are small JSON documents; a cap stops a client from making the
// controller buffer an arbitrarily large one.
const maxRequestBody = 1 << 20

// decodeJSON reads the request body into v. On failure it has already written
// the error response and returns false.
func decodeJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBody)
	if err := json.NewDecoder(r.Body).Decode(v); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			writeError(w, http.StatusRequestEntityTooLarge, "request body too large")
			return false
		}
		writeError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return false
	}
	return true
}

func (c *controller) handleCreateTimeshift(w http.ResponseWriter, r *http.Request) {
	var req api.CreateTimeshiftRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.Namespace == "" {
		writeError(w, http.StatusBadRequest, "namespace is required")
		return
	}
	if req.LabelSelector == "" {
		writeError(w, http.StatusBadRequest, "labelSelector is required")
		return
	}
	if _, err := labels.Parse(req.LabelSelector); err != nil {
		writeError(w, http.StatusBadRequest, "invalid labelSelector: "+err.Error())
		return
	}
	if req.Name != "" {
		if err := checkName(req.Name); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	target, err := parseTarget(req.Time)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if !req.Freeze && !shiftInRange(target) {
		writeError(w, http.StatusBadRequest, outOfRangeMsg)
		return
	}
	var ttl time.Duration
	if req.TTL != "" {
		var err error
		ttl, err = time.ParseDuration(req.TTL)
		if err != nil || ttl <= 0 {
			writeError(w, http.StatusBadRequest, "ttl must be a positive Go duration (e.g. \"1h\") or omitted for no expiry")
			return
		}
	}

	s, err := c.createTimeshift(r.Context(), req.Name, req.Namespace, req.LabelSelector, target, ttl, req.Freeze)
	if err != nil {
		if isNotFound(err) {
			writeError(w, http.StatusNotFound, err.Error())
			return
		}
		if isConflict(err) {
			writeError(w, http.StatusConflict, err.Error())
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, s.toResponse())
}

func (c *controller) handleGetTimeshift(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	s, err := c.getTimeshift(id)
	if err != nil {
		if isNotFound(err) {
			writeError(w, http.StatusNotFound, err.Error())
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, s.toResponse())
}

func (c *controller) handleUpdateTimeshift(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")

	var req api.UpdateTimeshiftRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.Time != "" && req.Duration != "" {
		writeError(w, http.StatusBadRequest, "provide either time or duration, not both")
		return
	}
	if req.Time == "" && req.Duration == "" {
		writeError(w, http.StatusBadRequest, "time or duration is required")
		return
	}

	var s *timeshift
	var err error
	if req.Duration != "" {
		delta, parseErr := time.ParseDuration(req.Duration)
		if parseErr != nil {
			writeError(w, http.StatusBadRequest, "duration must be a Go duration string (e.g. \"24h\"): "+parseErr.Error())
			return
		}
		s, err = c.advanceTimeshift(r.Context(), id, delta, req.Freeze)
	} else {
		target, parseErr := parseTarget(req.Time)
		if parseErr != nil {
			writeError(w, http.StatusBadRequest, parseErr.Error())
			return
		}
		if !req.Freeze && !shiftInRange(target) {
			writeError(w, http.StatusBadRequest, outOfRangeMsg)
			return
		}
		s, err = c.updateTimeshift(r.Context(), id, target, req.Freeze)
	}
	if err != nil {
		if isNotFound(err) {
			writeError(w, http.StatusNotFound, err.Error())
			return
		}
		if isConflict(err) {
			writeError(w, http.StatusConflict, err.Error())
			return
		}
		var invalid *invalidError
		if errors.As(err, &invalid) {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		// The controller worked; the agents did not take the change.
		var uf *updateFailedError
		if errors.As(err, &uf) {
			writeError(w, http.StatusBadGateway, err.Error())
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, s.toResponse())
}

func (c *controller) handleDeleteTimeshift(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := c.deleteTimeshift(r.Context(), id); err != nil {
		if isNotFound(err) {
			writeError(w, http.StatusNotFound, err.Error())
			return
		}
		// Some containers could not be put back on the real clock. The timeshift
		// was kept so the delete can be retried; this is not a success.
		var re *releaseError
		if errors.As(err, &re) {
			writeError(w, http.StatusBadGateway, err.Error())
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (c *controller) handleTimeshiftStatus(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	s, err := c.getTimeshift(id)
	if err != nil {
		if isNotFound(err) {
			writeError(w, http.StatusNotFound, err.Error())
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	// s is a private snapshot, so its handles can be read without a lock. The
	// agents are asked in parallel: a node that is down must not hold up the rest.
	handles := s.handles
	entries := make([]api.ContainerStatusEntry, len(handles))
	c.parallel(len(handles), func(i int) {
		h := handles[i]
		entry := api.ContainerStatusEntry{
			Pod:       h.pod,
			Container: h.container,
			NodeIP:    h.nodeIP,
		}
		hs, err := c.agents.GetStatus(r.Context(), h.nodeIP, h.agentHandle)
		if err != nil {
			entry.Error = err.Error()
		} else {
			entry.Status = hs
		}
		entries[i] = entry
	})

	writeJSON(w, http.StatusOK, api.TimeshiftStatusResponse{
		ID:         s.id,
		Name:       s.name,
		Namespace:  s.namespace,
		Containers: entries,
	})
}

func (c *controller) handleResolve(w http.ResponseWriter, r *http.Request) {
	ns := r.URL.Query().Get("namespace")
	sel := r.URL.Query().Get("selector")
	if ns == "" {
		writeError(w, http.StatusBadRequest, "namespace query parameter is required")
		return
	}
	if sel == "" {
		writeError(w, http.StatusBadRequest, "selector query parameter is required")
		return
	}
	if _, err := labels.Parse(sel); err != nil {
		writeError(w, http.StatusBadRequest, "invalid selector: "+err.Error())
		return
	}

	pods, err := c.k8s.CoreV1().Pods(ns).List(r.Context(), metav1.ListOptions{LabelSelector: sel})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "list pods: "+err.Error())
		return
	}

	resolved := make([]api.ResolvedPod, 0, len(pods.Items))
	for i := range pods.Items {
		pod := &pods.Items[i]
		var containers []string
		for _, cs := range containerStatuses(pod) {
			if cs.State.Running != nil {
				containers = append(containers, cs.Name)
			}
		}
		if len(containers) == 0 {
			continue
		}
		sort.Strings(containers)
		resolved = append(resolved, api.ResolvedPod{
			Name:       pod.Name,
			Namespace:  pod.Namespace,
			NodeIP:     pod.Status.HostIP,
			Containers: containers,
		})
	}
	sort.Slice(resolved, func(i, j int) bool { return resolved[i].Name < resolved[j].Name })

	writeJSON(w, http.StatusOK, api.ResolveResponse{Pods: resolved})
}

// ---------------------------------------------------------------------------

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v) //nolint:errcheck
}

func writeError(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, api.ErrorResponse{Error: msg})
}

func isNotFound(err error) bool {
	var nf *notFoundError
	return errors.As(err, &nf)
}

func isConflict(err error) bool {
	var ce *conflictError
	var nt *nameTakenError
	var ee *endingError
	return errors.As(err, &ce) || errors.As(err, &nt) || errors.As(err, &ee)
}

// Responses use UTC, where a zone offset can move a four-digit year out of range.
func parseTarget(value string) (time.Time, error) {
	target, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return time.Time{}, errors.New("time must be RFC3339: " + err.Error())
	}
	target = target.UTC()
	if y := target.Year(); y < 0 || y > 9999 {
		return time.Time{}, errors.New("time must be in years 0000 to 9999 in UTC")
	}
	return target, nil
}

// maxShift bounds how far from now an advancing timeshift may be. The registry
// keeps the offset in a time.Duration, which holds about ±292 years and saturates
// silently, so a time beyond that would be tracked, listed and advanced wrongly
// while the agents were given the right one. It is refused instead. A frozen
// timeshift holds an absolute instant and has no such limit.
const maxShift = 280 * 365 * 24 * time.Hour

// shiftInRange reports whether target is close enough to now to be represented
// as an advancing offset.
func shiftInRange(target time.Time) bool {
	limit := int64(maxShift / time.Second)
	d := target.Unix() - time.Now().Unix()
	return d > -limit && d < limit
}

const outOfRangeMsg = "time is more than 280 years from now, which an advancing timeshift cannot track; set freeze=true to pin the clock at that instant instead"

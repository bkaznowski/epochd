// Package sdk is the Go client library for the epochd controller API.
// It is safe to use from any OS and has no Linux-specific dependencies.
//
// Typical e2e test usage:
//
//	client := sdk.NewClient("http://epochd-controller.epochd.svc")
//	err := sdk.WithTime(ctx, client, "default", "app=my-svc", target, time.Hour,
//	    func(ctx context.Context, ts *sdk.Timeshift) error {
//	        // assertions here — containers see target as the current time
//	        return nil
//	    },
//	)
package sdk

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/bkaznowski/epochd/pkg/api"
)

// Client talks to the epochd controller over HTTP+JSON.
type Client struct {
	baseURL string
	http    *http.Client
	token   string
}

// NewClient returns a Client that targets controllerURL (e.g. "http://localhost:8080").
// Requests time out after 30 seconds by default; pass WithHTTPClient to use a
// client with other settings. A controller that requires authentication (the
// default) also needs WithToken.
func NewClient(controllerURL string) *Client {
	return &Client{
		baseURL: controllerURL,
		http:    &http.Client{Timeout: 30 * time.Second},
	}
}

// WithToken returns a copy of c that authenticates every request with the given
// bearer token, as the controller requires unless it was started with
// --allow-unauthenticated.
func (c *Client) WithToken(token string) *Client {
	cp := *c
	cp.token = token
	return &cp
}

// activeTimeout bounds how long the helpers wait for the containers, which normally have
// the fake time as soon as the timeshift is created.
const activeTimeout = time.Minute

// cleanupTimeout bounds the cleanup calls WithTime makes after its caller's
// context may already be gone.
const cleanupTimeout = 30 * time.Second

// path builds the URL path for one timeshift, escaping the id so that one
// containing a slash or a query character cannot address anything else.
func timeshiftPath(id string, suffix ...string) string {
	return "/timeshifts/" + url.PathEscape(id) + strings.Join(suffix, "")
}

// WithHTTPClient returns a copy of c that uses the given HTTP client.
func (c *Client) WithHTTPClient(h *http.Client) *Client {
	cp := *c
	cp.http = h
	return &cp
}

// ---------------------------------------------------------------------------
// Timeshift — typed representation of a controller timeshift
// ---------------------------------------------------------------------------

// Timeshift is a parsed representation of api.TimeshiftResponse with typed
// time fields instead of RFC3339 strings.
type Timeshift struct {
	ID            string
	Name          string // empty when none was given
	Namespace     string
	LabelSelector string
	Time          time.Time // to the nanosecond when Frozen, otherwise to the second
	Frozen        bool      // true when the clock does not advance past Time
	CreatedAt     time.Time // on the real clock
	ExpiresAt     time.Time // zero value when no TTL was set
	AppliedTo     []string  // "pod/container", sorted

	// Warnings lists containers that creating or updating the timeshift did not reach
	// ("pod/container: reason"). It is set only in the answer to that call, and only
	// when some containers took the change and others did not.
	Warnings []string
}

func timeshiftFromResponse(r api.TimeshiftResponse) (*Timeshift, error) {
	t, err := time.Parse(time.RFC3339, r.Time)
	if err != nil {
		return nil, fmt.Errorf("sdk: parse Time %q: %w", r.Time, err)
	}
	var exp time.Time
	if r.ExpiresAt != "" {
		exp, err = time.Parse(time.RFC3339, r.ExpiresAt)
		if err != nil {
			return nil, fmt.Errorf("sdk: parse ExpiresAt %q: %w", r.ExpiresAt, err)
		}
	}
	var created time.Time
	if r.CreatedAt != "" { // a controller before v0.29.0 does not send it
		created, err = time.Parse(time.RFC3339, r.CreatedAt)
		if err != nil {
			return nil, fmt.Errorf("sdk: parse CreatedAt %q: %w", r.CreatedAt, err)
		}
	}
	return &Timeshift{
		ID:            r.ID,
		Name:          r.Name,
		Namespace:     r.Namespace,
		LabelSelector: r.LabelSelector,
		Time:          t,
		Frozen:        r.Frozen,
		CreatedAt:     created,
		ExpiresAt:     exp,
		AppliedTo:     r.AppliedTo,
		Warnings:      r.Warnings,
	}, nil
}

// ---------------------------------------------------------------------------
// APIError
// ---------------------------------------------------------------------------

// APIError is returned when the controller responds with a 4xx or 5xx status.
type APIError struct {
	StatusCode int
	Message    string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("epochd: HTTP %d: %s", e.StatusCode, e.Message)
}

// IsNotFound reports whether err is a 404 response from the controller.
func IsNotFound(err error) bool {
	var ae *APIError
	if ok := isAPIError(err, &ae); ok {
		return ae.StatusCode == http.StatusNotFound
	}
	return false
}

// IsConflict reports whether err is a 409 response from the controller,
// meaning an active timeshift already targets one or more containers in the
// request, or already has the requested name. Delete or update it first. An update
// gets it too if the timeshift is being removed, but some containers could not be
// reset yet: delete it again.
func IsConflict(err error) bool {
	var ae *APIError
	if ok := isAPIError(err, &ae); ok {
		return ae.StatusCode == http.StatusConflict
	}
	return false
}

// isAPIError finds an *APIError anywhere in err's chain, so a caller that wraps
// the error it got from the client (fmt.Errorf with %w) can still classify it.
func isAPIError(err error, out **APIError) bool {
	return err != nil && errors.As(err, out)
}

// ---------------------------------------------------------------------------
// CRUD methods
// ---------------------------------------------------------------------------

// CreateOptions describes a new timeshift. Namespace, LabelSelector and Time are
// required.
type CreateOptions struct {
	// Name says what the timeshift is for, and can be passed instead of the ID to
	// every method that takes one. It must be a lowercase DNS label ("year-end"),
	// and unique among the active timeshifts of all namespaces. A controller before
	// v0.29.0 ignores it, and the Timeshift returned then has no Name.
	Name          string
	Namespace     string
	LabelSelector string
	Time          time.Time
	TTL           time.Duration // positive duration until expiry, or 0 for never
	Freeze        bool          // pin the clock at Time instead of letting it run on
}

// Create creates a new timeshift. It does what CreateTimeshift and
// CreateFrozenTimeshift do, and can also give the timeshift a name.
func (c *Client) Create(ctx context.Context, o CreateOptions) (*Timeshift, error) {
	if o.TTL < 0 {
		return nil, errors.New("sdk: TTL must be positive or zero for no expiry")
	}
	body := api.CreateTimeshiftRequest{
		Name:          o.Name,
		Namespace:     o.Namespace,
		LabelSelector: o.LabelSelector,
		Time:          o.Time.UTC().Format(time.RFC3339Nano),
		Freeze:        o.Freeze,
	}
	if o.TTL > 0 {
		body.TTL = o.TTL.String()
	}
	var resp api.TimeshiftResponse
	if err := c.do(ctx, http.MethodPost, "/timeshifts", body, &resp); err != nil {
		return nil, err
	}
	return timeshiftFromResponse(resp)
}

// CreateTimeshift creates a new timeshift for all running containers in ns
// that match labelSelector, setting their clock to target with time advancing
// at the real rate. Pass a positive ttl for automatic expiry; pass 0 for no expiry.
func (c *Client) CreateTimeshift(ctx context.Context, ns, labelSelector string, target time.Time, ttl time.Duration) (*Timeshift, error) {
	return c.createTimeshift(ctx, ns, labelSelector, target, ttl, false)
}

// CreateFrozenTimeshift creates a new timeshift with the clock frozen at target.
// Unlike CreateTimeshift, the containers see exactly target on every call to
// clock_gettime -- time never advances.
func (c *Client) CreateFrozenTimeshift(ctx context.Context, ns, labelSelector string, target time.Time, ttl time.Duration) (*Timeshift, error) {
	return c.createTimeshift(ctx, ns, labelSelector, target, ttl, true)
}

func (c *Client) createTimeshift(ctx context.Context, ns, labelSelector string, target time.Time, ttl time.Duration, freeze bool) (*Timeshift, error) {
	return c.Create(ctx, CreateOptions{
		Namespace: ns, LabelSelector: labelSelector, Time: target, TTL: ttl, Freeze: freeze,
	})
}

// ListTimeshifts returns all active timeshifts, sorted oldest-first.
func (c *Client) ListTimeshifts(ctx context.Context) ([]Timeshift, error) {
	var resp api.ListTimeshiftsResponse
	if err := c.do(ctx, http.MethodGet, "/timeshifts", nil, &resp); err != nil {
		return nil, err
	}
	out := make([]Timeshift, 0, len(resp.Timeshifts))
	for _, r := range resp.Timeshifts {
		ts, err := timeshiftFromResponse(r)
		if err != nil {
			return nil, err
		}
		out = append(out, *ts)
	}
	return out, nil
}

// GetTimeshift returns the timeshift with the given ID or name.
func (c *Client) GetTimeshift(ctx context.Context, id string) (*Timeshift, error) {
	var resp api.TimeshiftResponse
	if err := c.do(ctx, http.MethodGet, timeshiftPath(id), nil, &resp); err != nil {
		return nil, err
	}
	return timeshiftFromResponse(resp)
}

// UpdateTimeshift moves the target clock for an existing timeshift to target
// in advancing mode. If the timeshift was frozen, it becomes advancing.
//
// It returns an error only if no container took the new time. Any that kept the old
// one are listed in the Warnings of the result, and the controller tries them again.
func (c *Client) UpdateTimeshift(ctx context.Context, id string, target time.Time) (*Timeshift, error) {
	return c.updateTimeshift(ctx, id, target, false)
}

// FreezeTimeshift updates the target clock to target and switches the timeshift
// to freeze mode. Every call to clock_gettime in the targeted containers returns
// exactly target until the next UpdateTimeshift or FreezeTimeshift call.
// Containers that kept the old time are listed in the Warnings of the result.
func (c *Client) FreezeTimeshift(ctx context.Context, id string, target time.Time) (*Timeshift, error) {
	return c.updateTimeshift(ctx, id, target, true)
}

// AdvanceTimeshift advances the timeshift's clock by d (may be negative to
// rewind). For advancing timeshifts the offset grows by d; for frozen ones the
// frozen point shifts by d. The mode (frozen or advancing) is preserved.
// Containers that kept the old time are listed in the Warnings of the result.
func (c *Client) AdvanceTimeshift(ctx context.Context, id string, d time.Duration) (*Timeshift, error) {
	body := api.UpdateTimeshiftRequest{Duration: d.String()}
	var resp api.TimeshiftResponse
	if err := c.do(ctx, http.MethodPatch, timeshiftPath(id), body, &resp); err != nil {
		return nil, err
	}
	return timeshiftFromResponse(resp)
}

func (c *Client) updateTimeshift(ctx context.Context, id string, target time.Time, freeze bool) (*Timeshift, error) {
	body := api.UpdateTimeshiftRequest{
		Time:   target.UTC().Format(time.RFC3339Nano),
		Freeze: freeze,
	}
	var resp api.TimeshiftResponse
	if err := c.do(ctx, http.MethodPatch, timeshiftPath(id), body, &resp); err != nil {
		return nil, err
	}
	return timeshiftFromResponse(resp)
}

// DeleteTimeshift resets all injected containers back to the real clock and
// removes the timeshift from the controller registry.
func (c *Client) DeleteTimeshift(ctx context.Context, id string) error {
	return c.do(ctx, http.MethodDelete, timeshiftPath(id), nil, nil)
}

// TimeshiftStatus returns the live injection state for every container in the
// timeshift, as read from the trampoline state struct by each node agent.
func (c *Client) TimeshiftStatus(ctx context.Context, id string) (*api.TimeshiftStatusResponse, error) {
	var resp api.TimeshiftStatusResponse
	if err := c.do(ctx, http.MethodGet, timeshiftPath(id, "/status"), nil, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// Resolve returns the pods and running containers that would be targeted by a
// timeshift with the given namespace and label selector. No injection is
// performed and no controller state is changed.
func (c *Client) Resolve(ctx context.Context, ns, labelSelector string) ([]api.ResolvedPod, error) {
	q := url.Values{}
	q.Set("namespace", ns)
	q.Set("selector", labelSelector)
	var resp api.ResolveResponse
	if err := c.do(ctx, http.MethodGet, "/resolve?"+q.Encode(), nil, &resp); err != nil {
		return nil, err
	}
	return resp.Pods, nil
}

// ---------------------------------------------------------------------------
// WaitForActive
// ---------------------------------------------------------------------------

// WaitForActive polls /timeshifts/{id}/status every 250 ms until every
// container in the timeshift reports a successful injection (Status non-nil,
// no Error field) or until ctx is cancelled.
//
// A timeshift that has no containers at the moment, because all its pods are gone, is
// not active: WaitForActive waits for a pod that replaces them. So give ctx a deadline.
//
// A per-container injection error is returned immediately rather than retried
// — it indicates the agent rejected the injection and retrying is not useful.
//
// WaitForActive is called automatically by WithTime and WithFrozenTime before
// the user callback is invoked. Callers using CreateTimeshift or
// CreateFrozenTimeshift directly can call this method to confirm injection. It does
// not know about containers that the create could not reach: those are listed in the
// Warnings of the Timeshift that the create returned.
func (c *Client) WaitForActive(ctx context.Context, id string) error {
	for {
		st, err := c.TimeshiftStatus(ctx, id)
		if err != nil {
			return fmt.Errorf("sdk: WaitForActive: %w", err)
		}

		waiting := "it has no containers"
		if len(st.Containers) > 0 {
			waiting = ""
		}
		for _, cs := range st.Containers {
			if cs.Error != "" {
				return fmt.Errorf("sdk: WaitForActive: container %s/%s: %s",
					cs.Pod, cs.Container, cs.Error)
			}
			if cs.Status == nil {
				waiting = cs.Pod + "/" + cs.Container + " has not confirmed the fake time"
			}
		}
		if waiting == "" {
			return nil
		}

		select {
		case <-ctx.Done():
			return fmt.Errorf("sdk: WaitForActive: %s: %w", waiting, ctx.Err())
		case <-time.After(250 * time.Millisecond):
		}
	}
}

// ---------------------------------------------------------------------------
// WithTime / WithFrozenTime helpers
// ---------------------------------------------------------------------------

// WithTime creates a timeshift, waits for every targeted container to confirm
// injection via WaitForActive, calls fn, then deletes the timeshift — even if
// fn returns an error, panics or ends the test with t.FailNow. The timeshift id is available as ts.ID if fn needs to
// call UpdateTimeshift mid-test.
//
// If some of the matching containers could not be put on the fake clock, WithTime
// deletes the timeshift and returns an error that names them, without calling fn.
//
// ttl must be positive. WithTime is a scoped helper that always cleans up
// after itself; use CreateTimeshift directly if you need a timeshift that
// outlives a single function call.
//
// If both fn and the delete fail, both errors are combined into the returned
// error. See WithFrozenTime for freeze mode.
func WithTime(
	ctx context.Context,
	c *Client,
	ns, labelSelector string,
	target time.Time,
	ttl time.Duration,
	fn func(ctx context.Context, ts *Timeshift) error,
) error {
	return withTimeMode(ctx, c, ns, labelSelector, target, ttl, false, fn)
}

// WithFrozenTime creates a timeshift with the clock frozen at target, waits
// for injection, calls fn, then deletes the timeshift. Like WithTime, it returns an
// error without calling fn if it could not reach every matching container.
// Every call to clock_gettime in the targeted containers returns exactly target
// for the duration of the callback.
func WithFrozenTime(
	ctx context.Context,
	c *Client,
	ns, labelSelector string,
	target time.Time,
	ttl time.Duration,
	fn func(ctx context.Context, ts *Timeshift) error,
) error {
	return withTimeMode(ctx, c, ns, labelSelector, target, ttl, true, fn)
}

func withTimeMode(
	ctx context.Context,
	c *Client,
	ns, labelSelector string,
	target time.Time,
	ttl time.Duration,
	freeze bool,
	fn func(ctx context.Context, ts *Timeshift) error,
) error {
	if ttl <= 0 {
		return fmt.Errorf("sdk: WithTime/WithFrozenTime requires a positive ttl; use CreateTimeshift for no-expiry timeshifts")
	}
	ts, err := c.createTimeshift(ctx, ns, labelSelector, target, ttl, freeze)
	if err != nil {
		return fmt.Errorf("sdk: WithTime create: %w", err)
	}

	// Also when fn panics or calls t.FailNow, which never return here.
	returned := false
	defer func() {
		if !returned {
			c.cleanup(ctx, ts.ID) //nolint:errcheck // there is nobody to tell
		}
	}()

	if err = c.confirm(ctx, ts); err != nil {
		err = fmt.Errorf("sdk: WithTime: %w", err)
	} else {
		err = fn(ctx, ts)
	}
	returned = true

	delErr := c.cleanup(ctx, ts.ID)
	switch {
	case delErr == nil:
		return err
	case err == nil:
		return fmt.Errorf("sdk: WithTime delete timeshift %s: %w", ts.ID, delErr)
	default:
		return fmt.Errorf("%w; also failed to delete timeshift %s: %w", err, ts.ID, delErr)
	}
}

// confirm returns nil once every container that ts was created for has the fake time.
func (c *Client) confirm(ctx context.Context, ts *Timeshift) error {
	if err := missedError(ts); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, activeTimeout)
	defer cancel()
	return c.WaitForActive(ctx, ts.ID)
}

// missedError returns an error if creating ts left some of the matching containers on
// the real clock, and nil if it reached them all. WaitForActive cannot tell: the
// timeshift does not hold the containers it missed, so its status leaves them out.
func missedError(ts *Timeshift) error {
	if len(ts.Warnings) == 0 {
		return nil
	}
	return fmt.Errorf("not every matching container could be put on the fake clock: %s", strings.Join(ts.Warnings, "; "))
}

// cleanup deletes a timeshift. The caller's context may be spent by now (a test deadline
// that fn ran into, say); the delete must still go out, or the containers stay on a fake
// clock until the TTL catches them.
func (c *Client) cleanup(ctx context.Context, id string) error {
	delCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()
	return c.DeleteTimeshift(delCtx, id)
}

// ---------------------------------------------------------------------------
// HTTP transport
// ---------------------------------------------------------------------------

func (c *Client) do(ctx context.Context, method, path string, reqBody, respBody any) error {
	var bodyReader io.Reader
	if reqBody != nil {
		b, err := json.Marshal(reqBody)
		if err != nil {
			return fmt.Errorf("sdk: marshal request: %w", err)
		}
		bodyReader = bytes.NewReader(b)
	}

	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, bodyReader)
	if err != nil {
		return fmt.Errorf("sdk: build request: %w", err)
	}
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("sdk: %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		var errResp api.ErrorResponse
		_ = json.NewDecoder(resp.Body).Decode(&errResp)
		msg := errResp.Error
		if msg == "" {
			msg = resp.Status
		}
		return &APIError{StatusCode: resp.StatusCode, Message: msg}
	}

	if respBody != nil && resp.StatusCode != http.StatusNoContent {
		if err := json.NewDecoder(resp.Body).Decode(respBody); err != nil {
			return fmt.Errorf("sdk: decode response: %w", err)
		}
	}
	return nil
}

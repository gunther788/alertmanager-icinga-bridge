// SPDX-License-Identifier: Apache-2.0

// Package icinga2 provides the HTTP client to talk to the Icinga API
package icinga2

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/NETWAYS/alertmanager-icinga-bridge/internal/config"
)

const (
	icingaActionProcessCheckResultEndpoint = "/v1/actions/process-check-result/"
	icingaHostEndpoint                     = "/v1/objects/hosts/"
	icingaServiceEndpoint                  = "/v1/objects/services/"
	icingaDowntimeEndpoint                 = "/v1/objects/downtimes/"
	icingaScheduleDowntimeEndpoint         = "/v1/actions/schedule-downtime/"
	icingaRemoveDowntimeEndpoint           = "/v1/actions/remove-downtime/"
)

// keyAttrs is the attributes key of API request bodies
const keyAttrs = "attrs"

// unmodifiableServiceAttrs cannot be changed on an existing service
var unmodifiableServiceAttrs = []string{"host_name", "zone"}

var (
	ErrNotFound            = errors.New("no objects found")
	ErrNoEndpointReachable = errors.New("no Icinga endpoint reachable")
	ErrAlreadyExists       = errors.New("object already exists")
)

// Client is what we use to talk to the Icinga2 API
type Client struct {
	IcingaURL  []string
	Username   string
	Password   string
	httpClient *http.Client
	logger     *slog.Logger
	config     *config.Config
}

func NewClient(config *config.Config, logger *slog.Logger) *Client {
	var rt http.RoundTripper = &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   30 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		DisableKeepAlives:   config.IcingaDisableKeepAlives,
		ForceAttemptHTTP2:   true,
		TLSHandshakeTimeout: 30 * time.Second,
		TLSClientConfig:     config.IcingaTLSConfig,
	}

	client := &http.Client{
		// We could also use a context.WithTimeout for the requests
		Timeout:   10 * time.Second,
		Transport: rt,
	}

	return &Client{
		IcingaURL:  config.IcingaURL,
		Username:   config.IcingaUser,
		Password:   config.IcingaPassword,
		httpClient: client,
		config:     config,
		logger:     logger,
	}
}

// Do is a small wrapper that tries the given request against all given Icinga API endpoints
func (c *Client) Do(req *http.Request, path string) (*http.Response, error) {
	var endpointErrors strings.Builder

	for _, base := range c.IcingaURL {
		// Since we determine what the path is this probably won't fail
		req.URL, _ = req.URL.Parse(base + path)

		// Reset the body for the attempt, http.Client.Do always drains/closes
		if req.GetBody != nil {
			body, _ := req.GetBody()
			req.Body = body
		}

		c.logger.Debug(fmt.Sprintf("Calling Icinga API at %s", req.URL), "component", "icinga")

		req.Header.Set("User-Agent", c.userAgent())
		req.Header.Set("Accept", "application/json")
		req.Header.Set("Content-Type", "application/json")

		req.SetBasicAuth(c.Username, c.Password)

		resp, err := c.httpClient.Do(req)

		if err != nil {
			c.logger.Warn(fmt.Sprintf("Icinga API not reachable at %s. Trying next endpoint", req.URL), "component", "icinga", "error", err.Error())
			fmt.Fprintf(&endpointErrors, " error: '%s' from '%s'", req.URL, err.Error())

			// Trying the next endpoint
			continue
		}

		if resp.StatusCode >= 500 {
			errBody := readErrorBody(resp)

			c.logger.Warn(fmt.Sprintf("Icinga API at %s returned HTTP %d. Trying next endpoint", req.URL, resp.StatusCode), "component", "icinga", "error", errBody)
			fmt.Fprintf(&endpointErrors, " error: '%d' from '%s': %s", resp.StatusCode, req.URL, errBody)

			continue
		}

		return resp, nil
	}

	return nil, fmt.Errorf("%w: %s", ErrNoEndpointReachable, endpointErrors.String())
}

// ProcessCheckResult handles a process-check-result with a given Action
func (c *Client) ProcessCheckResult(ctx context.Context, action Action) error {
	c.logger.Debug("Processing CheckResult at Icinga API", "component", "icinga")

	data, errMarshal := json.Marshal(action)

	if errMarshal != nil {
		return fmt.Errorf("error encoding request: %w", errMarshal)
	}

	c.logger.Debug("Sending process-check-result", "component", "icinga", "data", string(data))

	req, errReq := http.NewRequestWithContext(ctx, http.MethodPost, "", bytes.NewReader(data))

	if errReq != nil {
		return errReq
	}

	res, errDo := c.Do(req, icingaActionProcessCheckResultEndpoint)

	if errDo != nil {
		return errDo
	}

	defer closeBody(res)

	if res.StatusCode == http.StatusNotFound {
		return ErrNotFound
	}

	errStatus := checkStatus(res)
	if errStatus != nil {
		return errStatus
	}

	errResults := checkResults(res)
	if errResults != nil {
		return errResults
	}

	c.logger.Debug("Processed CheckResult at Icinga API", "component", "icinga")

	return nil
}

// GetHost returns the host that matches the given name
func (c *Client) GetHost(ctx context.Context, name string) (Host, error) {
	c.logger.Debug("Fetching host from Icinga API", "component", "icinga")

	req, errReq := http.NewRequestWithContext(ctx, http.MethodGet, "", nil)

	if errReq != nil {
		return Host{}, errReq
	}

	res, errDo := c.Do(req, icingaHostEndpoint+url.PathEscape(name))

	if errDo != nil {
		return Host{}, errDo
	}

	defer res.Body.Close()

	if res.StatusCode == http.StatusNotFound {
		return Host{}, ErrNotFound
	}

	errStatus := checkStatus(res)
	if errStatus != nil {
		return Host{}, errStatus
	}

	bodyBytes, errReadBody := io.ReadAll(res.Body)

	if errReadBody != nil {
		return Host{}, fmt.Errorf("could not read HTTP body: %w", errReadBody)
	}

	result := HostResults{}

	errDecode := json.Unmarshal(bodyBytes, &result)

	if errDecode != nil {
		c.logger.Debug("Response body: " + string(bodyBytes))
		return Host{}, fmt.Errorf("could not unmarshal JSON: %w", errDecode)
	}

	if len(result.Results) < 1 {
		return Host{}, ErrNotFound
	}

	host := result.Results[0].Host

	c.logger.Debug("Fetched host from Icinga API", "component", "icinga")

	return host, nil
}

// GetService returns the service that matches the given name
func (c *Client) GetService(ctx context.Context, name string) (Service, error) {
	c.logger.Debug("Fetching service from Icinga API", "component", "icinga")

	req, errReq := http.NewRequestWithContext(ctx, http.MethodGet, "", nil)

	if errReq != nil {
		return Service{}, errReq
	}

	res, errDo := c.Do(req, icingaServiceEndpoint+name)

	if errDo != nil {
		return Service{}, errDo
	}

	defer res.Body.Close()

	if res.StatusCode == http.StatusNotFound {
		return Service{}, ErrNotFound
	}

	errStatus := checkStatus(res)
	if errStatus != nil {
		return Service{}, errStatus
	}

	bodyBytes, errReadBody := io.ReadAll(res.Body)

	if errReadBody != nil {
		return Service{}, fmt.Errorf("could not read HTTP body: %w", errReadBody)
	}

	result := ServiceResults{}

	errDecode := json.Unmarshal(bodyBytes, &result)

	if errDecode != nil {
		c.logger.Debug("Response body: " + string(bodyBytes))
		return Service{}, fmt.Errorf("could not unmarshal JSON: %w", errDecode)
	}

	if len(result.Results) < 1 {
		return Service{}, ErrNotFound
	}

	service := result.Results[0].Service

	c.logger.Debug("Fetched service from Icinga API", "component", "icinga")

	return service, nil
}

// GetServices returns all services that match the given filter
func (c *Client) GetServices(ctx context.Context, filter QueryFilter) ([]Service, error) {
	c.logger.Debug("Fetching services from Icinga API", "component", "icinga")

	data, errMarshal := json.Marshal(filter)

	if errMarshal != nil {
		return []Service{}, fmt.Errorf("error encoding request: %w", errMarshal)
	}

	req, errReq := newQueryRequest(ctx, data)

	if errReq != nil {
		return []Service{}, errReq
	}

	res, errDo := c.Do(req, icingaServiceEndpoint)

	if errDo != nil {
		return []Service{}, errDo
	}

	defer res.Body.Close()

	if res.StatusCode == http.StatusNotFound {
		return []Service{}, ErrNotFound
	}

	errStatus := checkStatus(res)
	if errStatus != nil {
		return []Service{}, errStatus
	}

	bodyBytes, errReadBody := io.ReadAll(res.Body)

	if errReadBody != nil {
		return []Service{}, fmt.Errorf("could not read HTTP body: %w", errReadBody)
	}

	result := ServiceResults{}

	errDecode := json.Unmarshal(bodyBytes, &result)

	if errDecode != nil {
		c.logger.Debug("Response body: " + string(bodyBytes))
		return []Service{}, fmt.Errorf("could not unmarshal JSON: %w", errDecode)
	}

	services := make([]Service, 0, len(result.Results))

	for _, result := range result.Results {
		services = append(services, result.Service)
	}

	c.logger.Debug("Fetched services from Icinga API", "component", "icinga")

	return services, nil
}

// CreateService creates the given service at the Icinga API
func (c *Client) CreateService(ctx context.Context, service Service) error {
	c.logger.Debug("Creating service at Icinga API", "component", "icinga")

	serviceCreate := ServiceCreate{Templates: service.Templates, Attrs: service}
	// Strip "name" from create payload
	serviceCreate.Attrs.Name = ""

	data, errMarshal := json.Marshal(serviceCreate)

	if errMarshal != nil {
		return fmt.Errorf("error encoding request: %w", errMarshal)
	}

	req, errReq := http.NewRequestWithContext(ctx, http.MethodPut, "", bytes.NewReader(data))

	if errReq != nil {
		return errReq
	}

	res, errDo := c.Do(req, icingaServiceEndpoint+service.FullName())

	if errDo != nil {
		return errDo
	}

	defer closeBody(res)

	errStatus := checkStatus(res)
	if errStatus != nil {
		return errStatus
	}

	errResults := checkResults(res)
	if errResults != nil {
		return errResults
	}

	c.logger.Debug("Created service at Icinga API", "component", "icinga")

	return nil
}

// UpdateService updates the given service at the Icinga API
func (c *Client) UpdateService(ctx context.Context, service Service) error {
	c.logger.Debug("Updating service at Icinga API", "component", "icinga")

	path := icingaServiceEndpoint + service.FullName()

	// Strip "name" from update payload
	service.Name = ""

	attrsJSON, errMarshal := json.Marshal(service)
	if errMarshal != nil {
		return fmt.Errorf("error encoding request: %w", errMarshal)
	}

	var attrs map[string]any

	errMarshal = json.Unmarshal(attrsJSON, &attrs)
	if errMarshal != nil {
		return fmt.Errorf("error encoding request: %w", errMarshal)
	}

	// Icinga refuses to modify these; they are only set when the service is created
	for _, attr := range unmodifiableServiceAttrs {
		delete(attrs, attr)
	}

	data, errMarshal := json.Marshal(map[string]any{keyAttrs: attrs})
	if errMarshal != nil {
		return fmt.Errorf("error encoding request: %w", errMarshal)
	}

	req, errReq := http.NewRequestWithContext(ctx, http.MethodPost, "", bytes.NewReader(data))

	if errReq != nil {
		return errReq
	}

	res, errDo := c.Do(req, path)

	if errDo != nil {
		return errDo
	}

	defer closeBody(res)

	errStatus := checkStatus(res)
	if errStatus != nil {
		return errStatus
	}

	errResults := checkResults(res)
	if errResults != nil {
		return errResults
	}

	c.logger.Debug("Updated service at Icinga API", "component", "icinga")

	return nil
}

// DeleteService removes the given service at the Icinga API
func (c *Client) DeleteService(ctx context.Context, name string) error {
	c.logger.Debug("Deleting service at Icinga API", "component", "icinga")

	req, errReq := http.NewRequestWithContext(ctx, http.MethodDelete, "", nil)

	if errReq != nil {
		return errReq
	}

	u := url.URL{
		Path: icingaServiceEndpoint + name,
	}

	params := url.Values{"cascade": []string{"1"}}

	u.RawQuery = params.Encode()

	res, errDo := c.Do(req, u.String())

	if errDo != nil {
		return errDo
	}

	defer closeBody(res)

	errStatus := checkStatus(res)
	if errStatus != nil {
		return errStatus
	}

	errResults := checkResults(res)
	if errResults != nil {
		return errResults
	}

	c.logger.Debug("Deleted service at Icinga API", "component", "icinga")

	return nil
}

// GetHosts returns all hosts that match the given filter
func (c *Client) GetHosts(ctx context.Context, filter QueryFilter) ([]Host, error) {
	c.logger.Debug("Fetching hosts from Icinga API", "component", "icinga")

	data, errMarshal := json.Marshal(filter)

	if errMarshal != nil {
		return nil, fmt.Errorf("error encoding request: %w", errMarshal)
	}

	req, errReq := newQueryRequest(ctx, data)

	if errReq != nil {
		return nil, errReq
	}

	res, errDo := c.Do(req, icingaHostEndpoint)

	if errDo != nil {
		return nil, errDo
	}

	defer closeBody(res)

	if res.StatusCode == http.StatusNotFound {
		return nil, nil
	}

	errStatus := checkStatus(res)
	if errStatus != nil {
		return nil, errStatus
	}

	result := HostResults{}

	errDecode := json.NewDecoder(res.Body).Decode(&result)

	if errDecode != nil {
		return nil, fmt.Errorf("could not unmarshal JSON: %w", errDecode)
	}

	hosts := make([]Host, 0, len(result.Results))

	for _, r := range result.Results {
		hosts = append(hosts, r.Host)
	}

	c.logger.Debug("Fetched hosts from Icinga API", "component", "icinga", "count", len(hosts))

	return hosts, nil
}

// CreateHost creates a host object with the given templates and attributes.
// If the host already exists, ErrAlreadyExists is returned.
func (c *Client) CreateHost(ctx context.Context, name string, templates []string, attrs map[string]any) error {
	c.logger.Debug("Creating host at Icinga API", "component", "icinga", "host", name)

	data, errMarshal := json.Marshal(map[string]any{
		"templates": templates,
		keyAttrs:    attrs,
	})

	if errMarshal != nil {
		return fmt.Errorf("error encoding request: %w", errMarshal)
	}

	req, errReq := http.NewRequestWithContext(ctx, http.MethodPut, "", bytes.NewReader(data))

	if errReq != nil {
		return errReq
	}

	res, errDo := c.Do(req, icingaHostEndpoint+url.PathEscape(name))

	if errDo != nil {
		if strings.Contains(errDo.Error(), "already exists") {
			return fmt.Errorf("%w: %s", ErrAlreadyExists, name)
		}

		return errDo
	}

	defer closeBody(res)

	errStatus := checkStatus(res)
	if errStatus != nil {
		return errStatus
	}

	errResults := checkResults(res)
	if errResults != nil {
		return errResults
	}

	c.logger.Debug("Created host at Icinga API", "component", "icinga", "host", name)

	return nil
}

// DeleteHost removes the given host (and everything that depends on it) at the Icinga API
func (c *Client) DeleteHost(ctx context.Context, name string) error {
	c.logger.Debug("Deleting host at Icinga API", "component", "icinga", "host", name)

	req, errReq := http.NewRequestWithContext(ctx, http.MethodDelete, "", nil)

	if errReq != nil {
		return errReq
	}

	res, errDo := c.Do(req, icingaHostEndpoint+url.PathEscape(name)+"?cascade=1")

	if errDo != nil {
		return errDo
	}

	defer closeBody(res)

	if res.StatusCode == http.StatusNotFound {
		return ErrNotFound
	}

	errStatus := checkStatus(res)
	if errStatus != nil {
		return errStatus
	}

	errResults := checkResults(res)
	if errResults != nil {
		return errResults
	}

	c.logger.Debug("Deleted host at Icinga API", "component", "icinga", "host", name)

	return nil
}

// GetServiceStates returns the services matching the filter with their last check results
func (c *Client) GetServiceStates(ctx context.Context, filter string) ([]ServiceState, error) {
	var result struct {
		Results []struct {
			Attrs ServiceState `json:"attrs"`
		} `json:"results"`
	}

	body := map[string]any{
		"filter": filter,
		keyAttrs: []string{"name", "host_name", "state", "last_state_change", "downtime_depth", "vars", "last_check_result"},
	}

	err := c.query(ctx, icingaServiceEndpoint, body, &result)
	if err != nil {
		return nil, err
	}

	services := make([]ServiceState, 0, len(result.Results))
	for _, r := range result.Results {
		services = append(services, r.Attrs)
	}

	return services, nil
}

// GetDowntimes returns the downtimes matching the filter
func (c *Client) GetDowntimes(ctx context.Context, filter string) ([]Downtime, error) {
	var result struct {
		Results []struct {
			Attrs Downtime `json:"attrs"`
		} `json:"results"`
	}

	err := c.query(ctx, icingaDowntimeEndpoint, QueryFilter{Filter: filter}, &result)
	if err != nil {
		return nil, err
	}

	downtimes := make([]Downtime, 0, len(result.Results))
	for _, r := range result.Results {
		downtimes = append(downtimes, r.Attrs)
	}

	return downtimes, nil
}

// ScheduleDowntime schedules a downtime
func (c *Client) ScheduleDowntime(ctx context.Context, downtime ScheduleDowntime) error {
	return c.action(ctx, icingaScheduleDowntimeEndpoint, downtime)
}

// UpdateServiceAttrs modifies attributes of a service, e.g. {"vars.alerts": {}}
func (c *Client) UpdateServiceAttrs(ctx context.Context, fullName string, attrs map[string]any) error {
	return c.action(ctx, icingaServiceEndpoint+fullName, map[string]any{keyAttrs: attrs})
}

// RemoveDowntime removes the downtime with the given full name ("host!service!name")
func (c *Client) RemoveDowntime(ctx context.Context, fullName string) error {
	return c.action(ctx, icingaRemoveDowntimeEndpoint, map[string]string{"downtime": fullName})
}

// query sends a GET request with a JSON body to an object endpoint and decodes the results
func (c *Client) query(ctx context.Context, path string, body any, results any) error {
	data, errMarshal := json.Marshal(body)

	if errMarshal != nil {
		return fmt.Errorf("error encoding request: %w", errMarshal)
	}

	req, errReq := newQueryRequest(ctx, data)

	if errReq != nil {
		return errReq
	}

	res, errDo := c.Do(req, path)

	if errDo != nil {
		return errDo
	}

	defer closeBody(res)

	// No matching objects
	if res.StatusCode == http.StatusNotFound {
		return nil
	}

	errStatus := checkStatus(res)
	if errStatus != nil {
		return errStatus
	}

	errDecode := json.NewDecoder(res.Body).Decode(results)
	if errDecode != nil {
		return fmt.Errorf("could not unmarshal JSON: %w", errDecode)
	}

	return nil
}

// action posts a request to an action endpoint
func (c *Client) action(ctx context.Context, path string, body any) error {
	data, errMarshal := json.Marshal(body)

	if errMarshal != nil {
		return fmt.Errorf("error encoding request: %w", errMarshal)
	}

	req, errReq := http.NewRequestWithContext(ctx, http.MethodPost, "", bytes.NewReader(data))

	if errReq != nil {
		return errReq
	}

	res, errDo := c.Do(req, path)

	if errDo != nil {
		return errDo
	}

	defer closeBody(res)

	if res.StatusCode == http.StatusNotFound {
		return ErrNotFound
	}

	errStatus := checkStatus(res)
	if errStatus != nil {
		return errStatus
	}

	return checkResults(res)
}

// newQueryRequest returns a query with a JSON body (filter, attrs). It is sent as POST with
// X-HTTP-Method-Override: GET, as the Icinga documentation recommends: proxies and other
// middle boxes do not reliably pass GET requests with a body.
func newQueryRequest(ctx context.Context, body []byte) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}

	req.Header.Set("X-Http-Method-Override", http.MethodGet)

	return req, nil
}

// StatusError is returned for responses from the Icinga API that indicate a failure
type StatusError struct {
	StatusCode int
	Body       string
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("Icinga API returned HTTP %d: %s", e.StatusCode, e.Body)
}

// checkStatus returns a StatusError if the response does not indicate success
func checkStatus(res *http.Response) error {
	if res.StatusCode >= 200 && res.StatusCode < 300 {
		return nil
	}

	return &StatusError{StatusCode: res.StatusCode, Body: readErrorBody(res)}
}

// checkResults returns an error if Icinga reports a failed object in a successful response:
// actions and object changes answer HTTP 200 with a result per object, e.g.
// {"results":[{"code":500,"status":"Attribute 'host_name' could not be set: ..."}]}
func checkResults(res *http.Response) error {
	var body struct {
		Results []struct {
			Code   float64 `json:"code"`
			Name   string  `json:"name"`
			Status string  `json:"status"`
			Errors []any   `json:"errors"`
		} `json:"results"`
	}

	data, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))

	// An empty or unexpected body leaves no results to check
	_ = json.Unmarshal(data, &body)

	for _, r := range body.Results {
		if r.Code >= 400 {
			return &StatusError{StatusCode: int(r.Code), Body: strings.TrimSpace(fmt.Sprintf("%s: %s %v", r.Name, r.Status, r.Errors))}
		}
	}

	return nil
}

// readErrorBody reads a short excerpt of the response body and closes it
func readErrorBody(res *http.Response) string {
	defer res.Body.Close()

	data, _ := io.ReadAll(io.LimitReader(res.Body, 4096))

	return strings.TrimSpace(string(data))
}

// userAgent returns the configured user agent
func (c *Client) userAgent() string {
	if c.config != nil && c.config.UserAgent != "" {
		return c.config.UserAgent
	}

	return config.DefaultUserAgent
}

// closeBody ensures the body is read and then closed.
// Used in calls where we don't need to read the body.
func closeBody(res *http.Response) {
	//nolint: errcheck
	io.Copy(io.Discard, res.Body)
	res.Body.Close()
}

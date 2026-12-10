package transport

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// DefaultMaxRequests applies when the provider configuration omits
// max_requests.
const DefaultMaxRequests = 4

// DefaultMaxExecRequests limits concurrent guest commands per node when
// NodeConfig.MaxExecRequests is zero.
const DefaultMaxExecRequests = 4

const (
	// The Proxmox proxy closes a request after 30 seconds.
	requestTimeout        = 45 * time.Second
	dialTimeout           = 10 * time.Second
	tlsHandshakeTimeout   = 10 * time.Second
	idleConnectionTimeout = 90 * time.Second

	// An exec-status response contains two base64 streams of up to 1 MiB each.
	responseBodyLimit = 8 << 20

	authorizationScheme = "PVEAPIToken="
	jsonContentType     = "application/json"
	statusClassSuccess  = 2
	statusClassDivisor  = 100
	authorizationHeader = "Authorization"

	// maxReadAttempts limits a GET to at most three attempts when its
	// connection closes before a response. retryInitialDelay and
	// retryDelayFactor set a 250 ms delay before the second attempt and a 1 s
	// delay before the third.
	maxReadAttempts   = 3
	retryInitialDelay = 250 * time.Millisecond
	retryDelayFactor  = 4

	execStartOperation = "exec"

	// closedIdleConnectionText is the text net/http returns when the server
	// closes a kept-alive connection. net/http does not export an error value
	// for this condition.
	closedIdleConnectionText = "server closed idle connection"
)

// The token has the form user@realm!tokenid=secret.
var tokenPattern = regexp.MustCompile(`^[^@!=\s]+@[^@!=\s]+![^!=\s]+=\S+$`)

// NodeConfig is the API endpoint of one hypervisor. APIToken is the full
// token string user@realm!tokenid=secret. Insecure skips TLS certificate
// verification. NodeName is the Proxmox node name in the API path, and an
// empty value selects the key of the node in the NewClient map.
type NodeConfig struct {
	Endpoint string
	APIToken string
	Insecure bool
	NodeName string

	// MaxExecRequests limits concurrent guest commands for this node
	// configuration. Zero selects DefaultMaxExecRequests; a negative value makes
	// NewClient return an error.
	MaxExecRequests int
}

// Result is the outcome of a command that ran to its end. ExitCode is the
// exit status of the command, and Stdout and Stderr are the bytes that it
// wrote.
type Result struct {
	Stdout   []byte
	Stderr   []byte
	ExitCode int
}

// Client calls the Proxmox VE API of each configured node and limits the
// concurrent requests per node.
type Client struct {
	nodes map[string]*nodeConnection
}

type nodeConnection struct {
	nodeName      string
	endpoint      string
	authorization string
	httpClient    *http.Client
	slots         chan struct{}
	execSlots     chan struct{}
}

type apiRequest struct {
	method        string
	operation     string
	query         url.Values
	body          []byte
	path          string
	retryAtCaller bool
}

func (request apiRequest) apiPath(guest Guest, nodeName string) string {
	if request.path != "" {
		return request.path
	}

	return guest.apiPath(nodeName, request.operation)
}

type apiEnvelope struct {
	Data json.RawMessage `json:"data"`
}

// NewClient returns a client for the named hypervisors. The key of each node
// is its Proxmox node name. maxRequests limits the concurrent API requests
// per node and must be at least 1.
func NewClient(nodes map[string]NodeConfig, maxRequests int) (*Client, error) {
	if maxRequests < 1 {
		return nil, fmt.Errorf("max_requests must be at least 1, got %d", maxRequests)
	}

	client := &Client{nodes: make(map[string]*nodeConnection, len(nodes))}
	for name, config := range nodes {
		connection, err := newNodeConnection(name, config, maxRequests)
		if err != nil {
			return nil, err
		}

		client.nodes[name] = connection
	}

	return client, nil
}

func newNodeConnection(name string, config NodeConfig, maxRequests int) (*nodeConnection, error) {
	endpoint, err := url.Parse(config.Endpoint)
	if err != nil {
		slog.Error("parse node endpoint failed", "node", name, "err", err)
		return nil, fmt.Errorf("node %q: parse endpoint: %w", name, err)
	}

	if endpoint.Scheme != "https" && endpoint.Scheme != "http" {
		return nil, fmt.Errorf("node %q: endpoint must start with https:// or http://", name)
	}

	if endpoint.Host == "" {
		return nil, fmt.Errorf("node %q: endpoint has no host", name)
	}

	if !tokenPattern.MatchString(config.APIToken) {
		return nil, fmt.Errorf(
			"node %q: api_token must have the form user@realm!tokenid=secret",
			name,
		)
	}

	maxExecRequests := config.MaxExecRequests
	if maxExecRequests == 0 {
		maxExecRequests = DefaultMaxExecRequests
	}

	if maxExecRequests < 1 {
		return nil, fmt.Errorf(
			"node %q: max_exec_requests must be at least 1, got %d",
			name,
			maxExecRequests,
		)
	}

	tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12}
	tlsConfig.InsecureSkipVerify = config.Insecure // #nosec G402 -- operator-configured Proxmox TLS insecure option
	dialer := &net.Dialer{Timeout: dialTimeout}
	transport := &http.Transport{
		DialContext:         dialer.DialContext,
		TLSClientConfig:     tlsConfig,
		TLSHandshakeTimeout: tlsHandshakeTimeout,
		IdleConnTimeout:     idleConnectionTimeout,
		MaxIdleConnsPerHost: maxRequests,
	}
	nodeName := config.NodeName
	if nodeName == "" {
		nodeName = name
	}

	return &nodeConnection{
		nodeName:      nodeName,
		endpoint:      strings.TrimRight(config.Endpoint, "/"),
		authorization: authorizationScheme + config.APIToken,
		httpClient:    &http.Client{Transport: transport, Timeout: requestTimeout},
		slots:         make(chan struct{}, maxRequests),
		execSlots:     make(chan struct{}, maxExecRequests),
	}, nil
}

// call sends one API request for the guest and returns the data member of the
// response. An unreachable guest returns an *UnreachableError. Every other
// failure returns an error that states the guest, the API path, the HTTP
// status, and the response text.
func (connection *nodeConnection) call(
	ctx context.Context,
	guest Guest,
	request apiRequest,
) (json.RawMessage, error) {
	apiPath := request.apiPath(guest, connection.nodeName)

	select {
	case connection.slots <- struct{}{}:
	case <-ctx.Done():
		slog.ErrorContext(
			ctx,
			"wait for a request slot ended",
			"node",
			guest.Node,
			"err",
			ctx.Err(),
		)

		return nil, fmt.Errorf(
			"%s: wait for a request slot for %s %s: %w",
			guest,
			request.method,
			apiPath,
			ctx.Err(),
		)
	}

	defer func() { <-connection.slots }()

	response, err := connection.send(ctx, guest, request, apiPath)
	if err != nil {
		return nil, err
	}

	defer func() { _ = response.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(response.Body, responseBodyLimit+1))
	if err != nil {
		slog.ErrorContext(
			ctx,
			"read api response failed",
			"guest",
			guest.String(),
			"path",
			apiPath,
			"err",
			err,
		)
		if isConnectionClosed(err) {
			err = &closedConnectionError{cause: err}
		}

		return nil, fmt.Errorf("%s: %s %s: read response: %w", guest, request.method, apiPath, err)
	}

	if len(body) > responseBodyLimit {
		return nil, fmt.Errorf(
			"%s: %s %s: response exceeds the body limit",
			guest,
			request.method,
			apiPath,
		)
	}

	if response.StatusCode/statusClassDivisor != statusClassSuccess {
		return nil, apiFailure(guest, request.method, apiPath, response, body)
	}

	var envelope apiEnvelope
	if err := json.Unmarshal(body, &envelope); err != nil {
		slog.ErrorContext(
			ctx,
			"api response is not a JSON document",
			"guest",
			guest.String(),
			"path",
			apiPath,
			"err",
			err,
		)

		return nil, fmt.Errorf(
			"%s: %s %s returned HTTP %d with a response that is not a JSON document: %w",
			guest,
			request.method,
			apiPath,
			response.StatusCode,
			err,
		)
	}

	return envelope.Data, nil
}

// acquireExecSlot waits to reserve an exec slot for the node and returns an
// error if ctx ends first.
func (connection *nodeConnection) acquireExecSlot(ctx context.Context, guest Guest) error {
	select {
	case connection.execSlots <- struct{}{}:
		return nil
	case <-ctx.Done():
		slog.ErrorContext(ctx, "wait for an exec slot ended", "node", guest.Node, "err", ctx.Err())
		return fmt.Errorf("%s: wait for an exec slot: %w", guest, ctx.Err())
	}
}

func (connection *nodeConnection) releaseExecSlot() {
	<-connection.execSlots
}

// send retries a GET after a closed connection unless the command caller
// handles recovery. It sends other methods once.
func (connection *nodeConnection) send(
	ctx context.Context,
	guest Guest,
	request apiRequest,
	apiPath string,
) (*http.Response, error) {
	maxAttempts := 1
	if request.method == http.MethodGet && !request.retryAtCaller {
		maxAttempts = maxReadAttempts
	}

	client := connection.httpClient
	delay := retryInitialDelay

	for attempt := 1; ; attempt++ {
		httpRequest, err := connection.newHTTPRequest(ctx, guest, request, apiPath)
		if err != nil {
			return nil, err
		}

		response, err := client.Do(httpRequest)
		if err == nil {
			return response, nil
		}

		if !isConnectionClosed(err) {
			slog.ErrorContext(
				ctx,
				"api request failed",
				"guest",
				guest.String(),
				"path",
				apiPath,
				"err",
				err,
			)

			return nil, fmt.Errorf("%s: %s %s: %w", guest, request.method, apiPath, err)
		}

		closed := &closedConnectionError{cause: err}
		if request.method == http.MethodPost && request.operation == execStartOperation {
			slog.ErrorContext(
				ctx,
				"exec start request lost its connection before a response",
				"guest",
				guest.String(),
				"path",
				apiPath,
				"err",
				err,
			)

			return nil, fmt.Errorf(
				"%s: %s %s: guest command may have started; the next plan reads the guest state again: %w",
				guest,
				request.method,
				apiPath,
				closed,
			)
		}

		if attempt >= maxAttempts {
			slog.ErrorContext(
				ctx,
				"api request failed",
				"guest",
				guest.String(),
				"path",
				apiPath,
				"attempt",
				attempt,
				"err",
				err,
			)

			return nil, fmt.Errorf("%s: %s %s: %w", guest, request.method, apiPath, closed)
		}

		slog.WarnContext(
			ctx,
			"provider retries api read after a closed connection",
			"method",
			request.method,
			"path",
			apiPath,
			"attempt",
			attempt,
			"err",
			err,
		)
		if err := waitForReadRetry(ctx, guest, request, apiPath, delay); err != nil {
			return nil, err
		}

		delay *= retryDelayFactor
	}
}

func waitForReadRetry(
	ctx context.Context,
	guest Guest,
	request apiRequest,
	apiPath string,
	delay time.Duration,
) error {
	timer := time.NewTimer(delay)
	select {
	case <-ctx.Done():
		timer.Stop()
		slog.ErrorContext(
			ctx,
			"context ended during the retry delay",
			"guest",
			guest.String(),
			"path",
			apiPath,
			"err",
			ctx.Err(),
		)

		return fmt.Errorf(
			"%s: %s %s: retry stopped because the context ended: %w",
			guest,
			request.method,
			apiPath,
			ctx.Err(),
		)
	case <-timer.C:
	}

	return nil
}

// isConnectionClosed returns true for a connection reset, an EOF, an
// unexpected EOF, or a closed idle connection.
func isConnectionClosed(err error) bool {
	if errors.Is(err, syscall.ECONNRESET) || errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}

	return strings.Contains(err.Error(), closedIdleConnectionText)
}

func (connection *nodeConnection) newHTTPRequest(
	ctx context.Context,
	guest Guest,
	request apiRequest,
	apiPath string,
) (*http.Request, error) {
	address := connection.endpoint + apiPath
	if len(request.query) > 0 {
		address += "?" + request.query.Encode()
	}

	var bodyReader io.Reader
	if request.body != nil {
		bodyReader = bytes.NewReader(request.body)
	}

	httpRequest, err := http.NewRequestWithContext(ctx, request.method, address, bodyReader)
	if err != nil {
		slog.ErrorContext(
			ctx,
			"build api request failed",
			"guest",
			guest.String(),
			"path",
			apiPath,
			"err",
			err,
		)

		return nil, fmt.Errorf("%s: %s %s: build request: %w", guest, request.method, apiPath, err)
	}

	httpRequest.Header.Set(authorizationHeader, connection.authorization)
	httpRequest.Header.Set("Accept", jsonContentType)
	if bodyReader != nil {
		httpRequest.Header.Set("Content-Type", jsonContentType)
	}

	return httpRequest, nil
}

// encodeJSON leaves the characters <, >, and & unescaped, because the request
// body limit of the API counts the encoded size.
func encodeJSON[T execStartBody | execAckBody | kernelModulesBody | containerConfigBody | containerShutdownBody |
	hostArtifactStageBody | HostArtifactInstall | hostSecretBody | hostUnitActionBody](
	value *T,
) ([]byte, error) {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		slog.Error("encode api request body failed", "err", err)
		return nil, fmt.Errorf("encode request body: %w", err)
	}

	return buffer.Bytes(), nil
}

// The Proxmox API writes the error message in the status line reason phrase
// and can repeat it in the body. The error text includes both.
func apiFailure(
	guest Guest,
	method string,
	apiPath string,
	response *http.Response,
	body []byte,
) error {
	reason := strings.TrimSpace(
		strings.TrimPrefix(response.Status, strconv.Itoa(response.StatusCode)),
	)
	text := reason
	bodyText := strings.TrimSpace(string(body))
	if bodyText != "" {
		if text != "" {
			text += "; "
		}

		text += bodyText
	}

	detail := fmt.Sprintf("%s %s returned HTTP %d: %s", method, apiPath, response.StatusCode, text)

	for _, pattern := range unreachablePatterns {
		if pattern.MatchString(text) {
			return &UnreachableError{guest: guest, detail: detail}
		}
	}

	return fmt.Errorf("%s: %s", guest, detail)
}

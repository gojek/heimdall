package httpclient

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"slices"
	"time"

	"github.com/gojek/heimdall/v8"
	"github.com/gojek/heimdall/v8/internal"
)

// Client is the http client implementation
type Client struct {
	client  heimdall.Doer
	plugins []heimdall.Plugin
	timeout *time.Duration

	retrier          heimdall.Retriable
	retryCount       int
	retryableCodes   []int
	retryErrorBudget *internal.ErrorBudget
}

const (
	defaultRetryCount  = 0
	defaultHTTPTimeout = 30 * time.Second
)

var _ heimdall.Client = (*Client)(nil)

// NewClient returns a new instance of http Client
func NewClient(opts ...Option) *Client {
	client := Client{
		client:     &http.Client{Timeout: defaultHTTPTimeout},
		retryCount: defaultRetryCount,
		retrier:    heimdall.NewNoRetrier(),
	}

	for _, opt := range opts {
		opt(&client)
	}

	client.updateHTTPTimeout()

	return &client
}

// AddPlugin Adds plugin to client
func (c *Client) AddPlugin(p heimdall.Plugin) {
	c.plugins = append(c.plugins, p)
}

// Get makes a HTTP GET request to provided URL
func (c *Client) Get(url string, headers http.Header) (*http.Response, error) {
	var response *http.Response
	request, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return response, fmt.Errorf("GET - request creation failed: %w", err)
	}

	request.Header = headers

	return c.Do(request)
}

// Post makes a HTTP POST request to provided URL and requestBody
func (c *Client) Post(url string, body io.Reader, headers http.Header) (*http.Response, error) {
	var response *http.Response
	request, err := http.NewRequest(http.MethodPost, url, body)
	if err != nil {
		return response, fmt.Errorf("POST - request creation failed: %w", err)
	}

	request.Header = headers

	return c.Do(request)
}

// Put makes a HTTP PUT request to provided URL and requestBody
func (c *Client) Put(url string, body io.Reader, headers http.Header) (*http.Response, error) {
	var response *http.Response
	request, err := http.NewRequest(http.MethodPut, url, body)
	if err != nil {
		return response, fmt.Errorf("PUT - request creation failed: %w", err)
	}

	request.Header = headers

	return c.Do(request)
}

// Patch makes a HTTP PATCH request to provided URL and requestBody
func (c *Client) Patch(url string, body io.Reader, headers http.Header) (*http.Response, error) {
	var response *http.Response
	request, err := http.NewRequest(http.MethodPatch, url, body)
	if err != nil {
		return response, fmt.Errorf("PATCH - request creation failed: %w", err)
	}

	request.Header = headers

	return c.Do(request)
}

// Delete makes a HTTP DELETE request with provided URL
func (c *Client) Delete(url string, headers http.Header) (*http.Response, error) {
	var response *http.Response
	request, err := http.NewRequest(http.MethodDelete, url, nil)
	if err != nil {
		return response, fmt.Errorf("DELETE - request creation failed: %w", err)
	}

	request.Header = headers

	return c.Do(request)
}

// Do makes an HTTP request with the native `http.Do` interface
func (c *Client) Do(request *http.Request) (*http.Response, error) {
	if origReqBody := request.Body; origReqBody != nil {
		defer func() {
			// close the original request body as internal.SetRequestGetBody wraps body with noop closer.
			_ = origReqBody.Close()
		}()
	}

	var reqGetBody internal.RequestGetBody
	var err error
	// Only SetRequestGetBody if retry is enabled to avoid unnecessary overhead for non-retry requests
	if c.retryCount > 0 {
		if err = internal.SetRequestGetBody(request); err != nil {
			return nil, err
		}
		// keeping a local variable just in case request.GetBody gets overridden by some plugins/middlewares
		reqGetBody = request.GetBody
	}

	var errs []error
	var response *http.Response

	for i := 0; i <= c.retryCount; i++ {
		if response != nil {
			_, _ = io.Copy(io.Discard, response.Body)
			_ = response.Body.Close()
		}
		if i > 0 {
			if err := internal.SleepInterruptible(request.Context(), c.retrier.NextInterval(i-1)); err != nil {
				errs = append(errs, err)
				c.reportError(request, err)
				// no point of retrying after context has been cancelled
				break
			}

			request, err = internal.CloneRequest(request, reqGetBody) // Clone the request to reset the body for retry
			if err != nil {
				errs = append(errs, err)
				c.reportError(request, err)
				break
			}
		}

		c.reportRequestStart(request)
		var err error
		response, err = c.client.Do(request)

		if err != nil {
			errs = append(errs, err)
			c.reportError(request, err)
			if c.skipRetry(request.Context()) {
				break
			}
			continue
		}
		c.reportRequestEnd(request, response)
		errs = nil // Clear errors from earlier attempts, as this one got a response

		if _, ok := slices.BinarySearch(c.retryableCodes, response.StatusCode); ok ||
			response.StatusCode >= http.StatusInternalServerError {
			if c.skipRetry(request.Context()) {
				break
			}
			continue
		}

		_ = c.retryErrorBudget.Success()
		break
	}

	return response, internal.BuildMultiError(errs)
}

func (c *Client) skipRetry(ctx context.Context) bool {
	if internal.IsCtxDone(ctx) {
		_ = c.retryErrorBudget.Success()
		return true
	}

	return c.retryErrorBudget.Failure()
}

func (c *Client) reportRequestStart(request *http.Request) {
	for _, plugin := range c.plugins {
		plugin.OnRequestStart(request)
	}
}

func (c *Client) reportError(request *http.Request, err error) {
	for _, plugin := range c.plugins {
		plugin.OnError(request, err)
	}
}

func (c *Client) reportRequestEnd(request *http.Request, response *http.Response) {
	for _, plugin := range c.plugins {
		plugin.OnRequestEnd(request, response)
	}
}

func (c *Client) updateHTTPTimeout() {
	if c.timeout == nil {
		return
	}

	if client, ok := c.client.(*http.Client); ok && client != nil {
		client.Timeout = *c.timeout
	}
}

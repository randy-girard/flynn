package httpclient

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"

	"github.com/randy-girard/flynn/pkg/httphelper"
	"github.com/randy-girard/flynn/pkg/stream"
	"golang.org/x/oauth2"
)

type DialFunc func(network, addr string) (net.Conn, error)

// maxErrorBody bounds how much of a non-200 JSON body is read to build the
// error.
const maxErrorBody = 64 << 10

type writeCloser interface {
	CloseWrite() error
}

type writerCloser interface {
	io.WriteCloser
	CloseWrite() error
}

type ReadWriteCloser interface {
	io.ReadWriteCloser
	CloseWrite() error
}

type Client struct {
	ErrNotFound error
	URL         string
	Key         string
	// Token, when set, authenticates requests with an Authorization: Bearer
	// header (a signed AccessToken JWT) instead of HTTP basic auth. It takes
	// precedence over Key, letting a caller present a short-lived, app-scoped
	// build token rather than the cluster-wide controller key.
	Token      string
	Host       string
	HTTP       *http.Client
	HijackDial DialFunc
	// HostAuthKey, when set, is sent as X-Flynn-Host-Auth so the controller
	// can allow flynn-host one-offs on datastore apps (backup, pg:psql).
	HostAuthKey string
	// Header is sent with every request. Set it before the first one.
	Header http.Header
}

func ToJSON(v interface{}) (io.Reader, error) {
	data, err := json.Marshal(v)
	return bytes.NewBuffer(data), err
}

func (c *Client) prepareReq(method, rawurl string, header http.Header, in interface{}) (*http.Request, error) {
	return c.prepareReqContext(context.Background(), method, rawurl, header, in)
}

// SizedBody is a request body whose length is known up front. It is sent
// as the Content-Length instead of chunked, so a server with a size limit can
// refuse it before the upload.
type SizedBody struct {
	io.Reader
	Size int64
}

func (c *Client) prepareReqContext(ctx context.Context, method, rawurl string, header http.Header, in interface{}) (*http.Request, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	var payload io.Reader
	size := int64(-1)
	switch v := in.(type) {
	case SizedBody:
		payload, size = v.Reader, v.Size
	case io.Reader:
		payload = v
	case nil:
	default:
		var err error
		payload, err = ToJSON(in)
		if err != nil {
			return nil, err
		}
	}

	req, err := http.NewRequestWithContext(ctx, method, rawurl, payload)
	if err != nil {
		return nil, err
	}
	if size >= 0 {
		req.ContentLength = size
		if size == 0 {
			req.Body = http.NoBody
		}
	}
	if header == nil {
		header = make(http.Header)
	}
	if header.Get("Content-Type") == "" {
		header.Set("Content-Type", "application/json")
	}
	req.Header = header
	for k, v := range c.Header {
		req.Header[k] = v
	}
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	} else if c.Key != "" {
		req.SetBasicAuth("", c.Key)
	}
	if c.HostAuthKey != "" {
		req.Header.Set(httphelper.HeaderFlynnHostAuth, c.HostAuthKey)
	}
	if c.Host != "" {
		req.Host = c.Host
	}
	return req, nil
}

func (c *Client) RawReq(method, path string, header http.Header, in, out interface{}) (*http.Response, error) {
	return c.RawReqWithContext(context.Background(), method, path, header, in, out)
}

func (c *Client) RawReqWithContext(ctx context.Context, method, path string, header http.Header, in, out interface{}) (*http.Response, error) {
	return c.RawReqWithHTTPContext(ctx, method, path, header, in, out, c.HTTP)
}

func (c *Client) RawReqWithHTTP(method, path string, header http.Header, in, out interface{}, client *http.Client) (*http.Response, error) {
	return c.RawReqWithHTTPContext(context.Background(), method, path, header, in, out, client)
}

func (c *Client) RawReqWithHTTPContext(ctx context.Context, method, path string, header http.Header, in, out interface{}, client *http.Client) (*http.Response, error) {
	rawurl := c.URL + path

	for {
		resp, err := c.rawReqContext(ctx, method, rawurl, header, in, out, client)

		// If this is a redirect then update the URL and try again.
		if resp != nil && resp.StatusCode == http.StatusTemporaryRedirect {
			resp.Body.Close()
			rawurl = resp.Header.Get("Location")
			continue
		}

		return resp, err
	}
}

func (c *Client) rawReqContext(ctx context.Context, method, rawurl string, header http.Header, in, out interface{}, client *http.Client) (*http.Response, error) {
	req, err := c.prepareReqContext(ctx, method, rawurl, header, in)
	if err != nil {
		return nil, err
	}
	res, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	if res.StatusCode != 200 {
		if res.StatusCode == http.StatusNoContent && out == nil {
			res.Body.Close()
			return res, nil
		}
		defer res.Body.Close()
		var body []byte
		if strings.Contains(res.Header.Get("Content-Type"), "application/json") {
			body, _ = io.ReadAll(io.LimitReader(res.Body, maxErrorBody))
			var jsonErr httphelper.JSONError
			// A JSON body that is not a JSONError (a proxy's {"error":...},
			// {}) decodes into an empty one whose Error() is ": ". Fall
			// through to the status error so the caller sees what answered.
			if err := json.Unmarshal(body, &jsonErr); err == nil && (jsonErr.Code != "" || jsonErr.Message != "") {
				// Only a refusal the controller marks as an app-grant
				// one gets the advice about dashboard app roles; any
				// other 403 keeps its message as sent (CORE-30-F2).
				if res.StatusCode == http.StatusForbidden && httphelper.IsAppGrantForbidden(jsonErr) {
					if jsonErr.Message != "" {
						jsonErr.Message += " "
					}
					jsonErr.Message += "If you signed in via the Flynn dashboard, your token is limited to the apps and roles granted there (View=app:read, Deploy=app:deploy, Manage=app:write, Admin=app:admin); ask an app Admin for a broader role or use cluster credentials (see `flynn help login`)."
				}
				return res, jsonErr
			}
		}
		if res.StatusCode == 404 {
			return res, c.ErrNotFound
		}
		msg := fmt.Sprintf("httpclient: raw req: unexpected status %d", res.StatusCode)
		if b := strings.TrimSpace(string(body)); b != "" && b != "{}" {
			msg += ": " + b
		}
		return res, &url.Error{
			Op:  req.Method,
			URL: req.URL.String(),
			Err: errors.New(msg),
		}
	}
	if out != nil {
		defer res.Body.Close()
		return res, json.NewDecoder(res.Body).Decode(out)
	}
	return res, nil
}

func (c *Client) Hijack(method, path string, header http.Header, in interface{}) (ReadWriteCloser, error) {
	uri, err := url.Parse(c.URL)
	if err != nil {
		return nil, err
	}

	addr := uri.Host
	if _, _, err := net.SplitHostPort(addr); err != nil { // host is missing port
		port := "443"
		if uri.Scheme == "http" {
			port = "80"
		}
		addr = net.JoinHostPort(addr, port)
	}

	dial := c.hijackDial(uri)

	conn, err := dial("tcp", addr)
	if err != nil {
		return nil, err
	}
	clientconn := httputil.NewClientConn(conn, nil)
	req, err := c.prepareReq(method, c.URL+path, header, in)
	if err != nil {
		return nil, err
	}

	if ot, ok := c.HTTP.Transport.(*oauth2.Transport); ok {
		t, err := ot.Source.Token()
		if err != nil {
			return nil, &url.Error{
				Op:  method,
				URL: path,
				Err: err,
			}
		}
		t.SetAuthHeader(req)
	}

	req.Header.Set("Connection", "upgrade")
	res, err := clientconn.Do(req)
	if err != nil && err != httputil.ErrPersistEOF {
		return nil, err
	}
	if res.StatusCode != http.StatusSwitchingProtocols {
		defer res.Body.Close()
		if strings.Contains(res.Header.Get("Content-Type"), "application/json") {
			var jsonErr httphelper.JSONError
			if err := json.NewDecoder(io.LimitReader(res.Body, maxErrorBody)).Decode(&jsonErr); err == nil && (jsonErr.Code != "" || jsonErr.Message != "") {
				return nil, jsonErr
			}
		}
		return nil, &url.Error{
			Op:  req.Method,
			URL: req.URL.String(),
			Err: fmt.Errorf("httpclient: unexpected status %d", res.StatusCode),
		}
	}
	var rwc io.ReadWriteCloser
	var buf *bufio.Reader
	rwc, buf = clientconn.Hijack()
	if buf.Buffered() > 0 {
		rwc = struct {
			io.Reader
			writerCloser
		}{
			io.MultiReader(io.LimitReader(buf, int64(buf.Buffered())), rwc),
			rwc.(writerCloser),
		}
	}
	return rwc.(ReadWriteCloser), nil
}

// hijackDial prefers an explicit HijackDial (pinned TLS), then the same Dial
// the HTTP client uses. flynn-host sets Transport.Dial to resolve *.discoverd
// via the discoverd API because systemd-resolved has no .discoverd zone.
// Falling back to net.Dial here would ignore that dialer and fail lookup.
func (c *Client) hijackDial(uri *url.URL) DialFunc {
	if c.HijackDial != nil {
		return c.HijackDial
	}
	t := httpTransport(c.HTTP)
	if uri.Scheme == "https" {
		if t != nil && t.DialTLS != nil {
			return t.DialTLS
		}
		if d := transportTCPDial(t); d != nil {
			return tlsWrapDial(d)
		}
		return tlsWrapDial(net.Dial)
	}
	if d := transportTCPDial(t); d != nil {
		return d
	}
	return net.Dial
}

func httpTransport(hc *http.Client) *http.Transport {
	if hc == nil || hc.Transport == nil {
		return nil
	}
	rt := hc.Transport
	if ot, ok := rt.(*oauth2.Transport); ok {
		rt = ot.Base
	}
	t, _ := rt.(*http.Transport)
	return t
}

func transportTCPDial(t *http.Transport) DialFunc {
	if t == nil {
		return nil
	}
	if t.Dial != nil {
		return t.Dial
	}
	if t.DialContext != nil {
		return func(network, addr string) (net.Conn, error) {
			return t.DialContext(context.Background(), network, addr)
		}
	}
	return nil
}

func tlsWrapDial(d DialFunc) DialFunc {
	return func(network, addr string) (net.Conn, error) {
		host, _, _ := net.SplitHostPort(addr)
		conn, err := d(network, addr)
		if err != nil {
			return nil, err
		}
		return struct {
			net.Conn
			writeCloser
		}{
			tls.Client(conn, &tls.Config{ServerName: host}),
			conn.(writeCloser),
		}, nil
	}
}

// Stream returns a stream.Stream for a specific method and path. in is an
// optional json object to be sent to the server via the body, and out is a
// required channel, to which the output will be streamed.
func (c *Client) Stream(method, path string, in, out interface{}) (stream.Stream, error) {
	return c.StreamWithHeader(method, path, make(http.Header), in, out)
}

func (c *Client) ResumingStream(method, path string, ch interface{}) (stream.Stream, error) {
	return c.ResumingStreamWithOptions(method, path, ch, StreamOptions{})
}

// ResumingStreamWithOptions is ResumingStream with options for a dropped
// connection.
func (c *Client) ResumingStreamWithOptions(method, path string, ch interface{}, opts StreamOptions) (stream.Stream, error) {
	// use a copy of the client with a zero timeout (it doesn't really
	// make sense to have a resuming stream with a timeout)
	httpClient := *c.HTTP
	httpClient.Timeout = 0

	connect := func(lastID int64) (*http.Response, error, bool) {
		header := http.Header{
			"Accept":        []string{"text/event-stream"},
			"Last-Event-Id": []string{strconv.FormatInt(lastID, 10)},
		}
		res, err := c.RawReqWithHTTP(method, path, header, nil, nil, &httpClient)
		return res, err, retryableStreamConnect(res, err, c.ErrNotFound)
	}
	return ResumingStreamWithOptions(connect, ch, opts)
}

// retryableStreamConnect reports whether a failed stream connect is worth
// another attempt within connectAttempts. A 4xx is the server's answer (a
// token that may not read the stream, a bad request, a gone object), so it
// fails at once. 408 and 429 are transient and stay retryable, as do 5xx
// and network errors (a controller restarting during an update).
func retryableStreamConnect(res *http.Response, err, notFound error) bool {
	if err == nil {
		return true
	}
	if notFound != nil && err == notFound {
		return false
	}
	if res == nil {
		return true
	}
	switch code := res.StatusCode; {
	case code == http.StatusRequestTimeout, code == http.StatusTooManyRequests:
		return true
	case code >= 400 && code < 500:
		return false
	}
	return true
}

func (c *Client) StreamWithHeader(method, path string, header http.Header, in, out interface{}) (stream.Stream, error) {
	header.Set("Accept", "text/event-stream")
	res, err := c.RawReq(method, path, header, in, nil)
	if err != nil {
		return nil, err
	}
	return Stream(res, out), nil
}

func (c *Client) Send(method, path string, in, out interface{}) error {
	return c.SendWithContext(context.Background(), method, path, in, out)
}

func (c *Client) SendWithContext(ctx context.Context, method, path string, in, out interface{}) error {
	return c.SendWithHeaderContext(ctx, method, path, nil, in, out)
}

func (c *Client) SendWithHeader(method, path string, header http.Header, in, out interface{}) error {
	return c.SendWithHeaderContext(context.Background(), method, path, header, in, out)
}

func (c *Client) SendWithHeaderContext(ctx context.Context, method, path string, header http.Header, in, out interface{}) error {
	h := http.Header{"Accept": []string{"application/json"}}
	for k, vs := range header {
		h[k] = vs
	}
	res, err := c.RawReqWithContext(ctx, method, path, h, in, out)
	if err == nil && out == nil {
		res.Body.Close()
	}
	return err
}

func (c *Client) PostWithHeader(path string, header http.Header, in, out interface{}) error {
	return c.SendWithHeader("POST", path, header, in, out)
}

func (c *Client) Put(path string, in, out interface{}) error {
	return c.Send("PUT", path, in, out)
}

func (c *Client) Post(path string, in, out interface{}) error {
	return c.Send("POST", path, in, out)
}

func (c *Client) Get(path string, out interface{}) error {
	return c.GetWithContext(context.Background(), path, out)
}

func (c *Client) GetWithContext(ctx context.Context, path string, out interface{}) error {
	return c.SendWithContext(ctx, "GET", path, nil, out)
}

func (c *Client) Delete(path string) error {
	return c.Send("DELETE", path, nil, nil)
}

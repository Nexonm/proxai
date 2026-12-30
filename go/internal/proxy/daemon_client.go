package proxy

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Client talks to the daemon over SocketPath.
type Client struct{ hc *http.Client }

func NewClient() *Client { return newClient(currentRuntime, 0) }

func newClient(resolve func() (runtimeLocation, error), pid int) *Client {
	tr := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		r, err := resolve()
		if err != nil {
			return nil, err
		}
		return r.dial(ctx, pid)
	}}
	return &Client{hc: &http.Client{Transport: tr}}
}

// Alive reports whether a daemon answers on the socket.
func (c *Client) Alive() bool {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, err := c.do(ctx, http.MethodGet, "/status?probe=0")
	return err == nil
}

func (c *Client) Status(probe bool) (*Status, error) {
	return c.StatusContext(context.Background(), probe)
}

func (c *Client) StatusContext(ctx context.Context, probe bool) (*Status, error) {
	path := "/status"
	if !probe {
		path += "?probe=0"
	}
	body, err := c.do(ctx, http.MethodGet, path)
	if err != nil {
		return nil, err
	}
	var st Status
	return &st, json.Unmarshal(body, &st)
}

// PingResult is the live tunnel's round trip, from GET /ping.
type PingResult struct {
	Route  string `json:"route"`
	PingMs int64  `json:"pingMs"`
}

func (c *Client) Ping() (*PingResult, error) {
	body, err := c.do(context.Background(), http.MethodGet, "/ping")
	if err != nil {
		return nil, err
	}
	var res PingResult
	return &res, json.Unmarshal(body, &res)
}

// Check runs CheckRoutes in the daemon.
func (c *Client) Check(routes []*Route) ([]CheckResult, error) {
	q := url.Values{}
	for _, r := range routes {
		q.Add("route", r.Name)
	}
	body, err := c.do(context.Background(), http.MethodPost, "/check?"+q.Encode())
	if err != nil {
		return nil, err
	}
	var res []CheckResult
	return res, json.Unmarshal(body, &res)
}

// Events streams the daemon status on every change until ctx is done or the
// daemon goes away; then the channel is closed.
func (c *Client) Events(ctx context.Context) (<-chan *Status, error) {
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://claude-proxy/events", nil)
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, err
	}
	ch := make(chan *Status)
	go func() {
		defer close(ch)
		defer resp.Body.Close()
		sc := bufio.NewScanner(resp.Body)
		sc.Buffer(make([]byte, 64<<10), 1<<20)
		for sc.Scan() {
			data, ok := strings.CutPrefix(sc.Text(), "data: ")
			if !ok {
				continue
			}
			var st Status
			if json.Unmarshal([]byte(data), &st) != nil {
				continue
			}
			select {
			case ch <- &st:
			case <-ctx.Done():
				return
			}
		}
	}()
	return ch, nil
}

func (c *Client) Log(since int64) (*LogChunk, error) {
	body, err := c.do(context.Background(), http.MethodGet, fmt.Sprintf("/log?since=%d", since))
	if err != nil {
		return nil, err
	}
	var chunk LogChunk
	return &chunk, json.Unmarshal(body, &chunk)
}

// Post calls a POST endpoint, e.g. "/up?route=fr".
func (c *Client) Post(path string) error {
	return c.PostContext(context.Background(), path)
}

func (c *Client) PostContext(ctx context.Context, path string) error {
	_, err := c.do(ctx, http.MethodPost, path)
	return err
}

func (c *Client) do(ctx context.Context, method, path string) ([]byte, error) {
	req, _ := http.NewRequestWithContext(ctx, method, "http://claude-proxy"+path, nil)
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return nil, errors.New(strings.TrimSpace(string(body)))
	}
	return body, nil
}

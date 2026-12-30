package proxy

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

type serviceTransport struct{}

func (serviceTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	status := http.StatusUnauthorized
	if r.URL.Host == "chatgpt.com" {
		status = http.StatusForbidden
	}
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader("")), Header: make(http.Header), Request: r}, nil
}

func TestProbeServices(t *testing.T) {
	got := ProbeServices(serviceTransport{})
	for _, name := range []string{"Anthropic", "OpenAI API"} {
		if got[name] == nil || !got[name].OK || got[name].Status != http.StatusUnauthorized {
			t.Errorf("%s: %+v", name, got[name])
		}
	}
	if c := got["ChatGPT"]; c == nil || c.OK || c.Status != http.StatusForbidden {
		t.Errorf("ChatGPT: %+v", c)
	}
}

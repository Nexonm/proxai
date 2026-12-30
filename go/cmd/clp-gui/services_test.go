package main

import (
	"proxai/internal/proxy"
	"testing"
)

func TestSelectedServices(t *testing.T) {
	for _, c := range []struct {
		lines []string
		want  []string
	}{
		{[]string{"/Applications/Claude.app/Contents/MacOS/Claude --flag"}, []string{"Anthropic"}},
		{[]string{"/Applications/ChatGPT.app/Contents/MacOS/Codex --flag"}, []string{"ChatGPT", "OpenAI API"}},
		{[]string{"/opt/bin/codex", "/opt/bin/claude"}, []string{"Anthropic", "ChatGPT", "OpenAI API"}},
		{[]string{"/bin/zsh -c echo claude"}, nil},
	} {
		got := selectedServices(c.lines)
		if len(got) != len(c.want) {
			t.Fatalf("%q: got %v, want %v", c.lines, got, c.want)
		}
		for _, name := range c.want {
			if !got[name] {
				t.Errorf("%q: missing %s", c.lines, name)
			}
		}
	}
}

func TestServiceChecksDoNotBlameOtherProvider(t *testing.T) {
	st := &proxy.Status{Services: map[string]*proxy.APICheck{"ChatGPT": {URL: "https://chatgpt.com/backend-api/", OK: true}, "OpenAI API": {URL: "https://api.openai.com/v1/models", OK: true}}}
	if banner, _ := probeBanner(st); banner != nil {
		t.Fatalf("unexpected banner: %+v", banner)
	}
	st.Services["ChatGPT"].OK = false
	if banner, title := probeBanner(st); banner == nil || title != "ChatGPT check failed" {
		t.Fatalf("got %q %+v", title, banner)
	}
}

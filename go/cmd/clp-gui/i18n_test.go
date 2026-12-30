package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"proxai/internal/proxy"
)

func TestLanguageSettingsBackwardCompatibility(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	if got := loadSettings().Language; got != "en" {
		t.Fatalf("default = %s", got)
	}
	if err := os.MkdirAll(filepath.Dir(settingsPath()), 0700); err != nil {
		t.Fatal(err)
	}
	for input, want := range map[string]string{`{"notifyDown":true}`: "en", `{"language":"ru"}`: "ru", `{"language":"de"}`: "en"} {
		if err := os.WriteFile(settingsPath(), []byte(input), 0600); err != nil {
			t.Fatal(err)
		}
		if got := loadSettings().Language; got != want {
			t.Fatalf("%s: %s != %s", input, got, want)
		}
	}
}

func TestRussianViewPreservesIdentifiers(t *testing.T) {
	st := &proxy.Status{State: "running", Route: &proxy.RouteInfo{Name: "Auto"}}
	v := buildView(proxy.EmptyConfig(), st, nil, time.Time{}, time.Now(), "", "ru")
	if v.Title != "Прокси подключён" || v.Subtitle != "Маршрут: Auto" || v.Status.Route.Name != "Auto" {
		t.Fatalf("localized view: %+v", v)
	}
	setup := buildView(proxy.EmptyConfig(), &proxy.Status{}, nil, time.Time{}, time.Now(), "server", "ru")
	if setup.Setup != "server" || setup.Title != "Добавьте свой сервер" || setup.Subtitle != "Шаг 2 из 3" {
		t.Fatalf("setup: %+v", setup)
	}
	st = &proxy.Status{State: "partial", Process: &proxy.ProcessInfo{Mode: "auto", LastError: "ssh: i/o timeout", Reconnects: 3}}
	v = buildView(proxy.EmptyConfig(), st, nil, time.Time{}, time.Now(), "", "ru")
	if v.Banner.Action != "reconnect" || !strings.Contains(v.Banner.Detail, "ssh: i/o timeout") || !strings.Contains(v.Banner.Detail, "Переподключений: 3") {
		t.Fatalf("banner: %+v", v.Banner)
	}
	if got := localizer("en")("Route: %s", "Auto"); got != "Route: Auto" {
		t.Fatal(got)
	}
	if got := localizer("ru")("Unknown diagnostic"); got != "Unknown diagnostic" {
		t.Fatal(got)
	}
}

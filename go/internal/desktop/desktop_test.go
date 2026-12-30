//go:build darwin

package desktop

import (
	"os"
	"path/filepath"
	"testing"
)

func bundle(t *testing.T, name string, files ...string) string {
	t.Helper()
	app := filepath.Join(t.TempDir(), name+".app")
	for _, f := range append(files, "Contents/Info.plist") {
		p := filepath.Join(app, f)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return app
}

func TestDetect(t *testing.T) {
	cases := []struct {
		name  string
		files []string
		kind  Kind
	}{
		{"Perplexity", []string{"Contents/Frameworks/Electron Framework.framework/Versions/A/Resources/resources.pak"}, Chromium},
		{"Vivaldi", []string{"Contents/Frameworks/Vivaldi Framework.framework/Versions/7.0/Resources/chrome_100_percent.pak"}, Chromium},
		{"Firefox Nightly", []string{"Contents/MacOS/firefox"}, Firefox},
		{"Notes", []string{"Contents/MacOS/Notes"}, ""},
	}
	for _, c := range cases {
		a, err := Detect(bundle(t, c.name, c.files...))
		if c.kind == "" {
			if err == nil {
				t.Errorf("%s: native app was accepted as %s", c.name, a.Kind)
			}
			continue
		}
		if err != nil || a.Kind != c.kind || !a.Custom || a.Group != GroupCustom {
			t.Errorf("%s: got %+v, %v; want kind %s", c.name, a, err, c.kind)
		}
	}
	if a, _ := Detect(bundle(t, "Firefox Nightly", "Contents/MacOS/firefox")); a.ID != "custom-firefox-nightly" {
		t.Errorf("id %q, want custom-firefox-nightly", a.ID)
	}
}

func TestRunning(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	exe := "/Applications/Cursor.app/Contents/MacOS/Cursor"
	plistCache.Store("/Applications/Cursor.app\x00CFBundleExecutable", "Cursor")
	cursor := App{ID: "cursor", Kind: Chromium}
	for _, c := range []struct {
		procs       []string
		up, proxied bool
	}{
		{[]string{"/sbin/launchd"}, false, false},
		{[]string{exe + " --proxy-server=http://127.0.0.1:1090 --proxy-bypass-list=localhost"}, true, true},
		{[]string{exe}, true, false},
		{[]string{exe + "Helper --type=renderer"}, false, false},
	} {
		up, proxied := running(cursor, "/Applications/Cursor.app", c.procs)
		if up != c.up || proxied != c.proxied {
			t.Errorf("%q: got %v %v, want %v %v", c.procs, up, proxied, c.up, c.proxied)
		}
	}

	chromeExe := "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome"
	plistCache.Store("/Applications/Google Chrome.app\x00CFBundleExecutable", "Google Chrome")
	chrome := App{ID: "chrome", Kind: Browser}
	usual := []string{chromeExe}
	if up, _ := running(chrome, "/Applications/Google Chrome.app", usual); up {
		t.Error("the usual Chrome profile counted as the proxy profile")
	}
	ours := []string{chromeExe + " --user-data-dir=" + profileDir(chrome) + " --proxy-server=http://127.0.0.1:1090"}
	if up, proxied := running(chrome, "/Applications/Google Chrome.app", ours); !up || !proxied {
		t.Error("the proxy profile is not seen")
	}
}

func TestPrefs(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	p := Prefs{Menu: []string{"claude"}}
	if err := p.save(); err != nil {
		t.Fatal(err)
	}
	if err := SetInMenu("codex", true); err != nil {
		t.Fatal(err)
	}
	if err := SetInMenu("claude", false); err != nil {
		t.Fatal(err)
	}
	if got := LoadPrefs().Menu; len(got) != 1 || got[0] != "codex" {
		t.Errorf("menu %v, want [codex]", got)
	}
	if err := SetInMenu("codex", false); err != nil {
		t.Fatal(err)
	}
	if got := LoadPrefs().Menu; got == nil {
		t.Error("an emptied menu turned back into the default")
	}

	app := bundle(t, "Perplexity", "Contents/Frameworks/Electron Framework.framework/Versions/A/Resources/resources.pak")
	a, err := AddCustom(app)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := AddCustom(app); err == nil {
		t.Error("the same app was added twice")
	}
	if f, err := Find(a.ID); err != nil || f.Bundles[0] != app {
		t.Errorf("Find(%s) = %+v, %v", a.ID, f, err)
	}
	if err := RemoveCustom(a.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := Find(a.ID); err == nil {
		t.Error("removed app is still found")
	}
}

func TestCatalogIDs(t *testing.T) {
	seen := map[string]bool{}
	for _, a := range Catalog {
		if seen[a.ID] || a.ID == "" || a.Name == "" {
			t.Errorf("bad catalog entry %+v", a)
		}
		seen[a.ID] = true
		if (a.Kind == CLI) != (a.Bin != "") || (a.Kind != CLI) != (len(a.Bundles) > 0) {
			t.Errorf("%s: a CLI app needs Bin, a Mac app needs Bundles", a.ID)
		}
	}
}

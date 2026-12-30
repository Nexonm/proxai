package main

import (
	"fmt"

	"proxai/internal/desktop"
)

// Apps is the Apps tab and the popover's app grid.
func (g *GUI) Apps() []desktop.State { return desktop.List() }

// OpenApp opens an app through the proxy; a terminal tool opens in Terminal.
func (g *GUI) OpenApp(id string) error {
	a, err := desktop.Find(id)
	if err != nil {
		return err
	}
	if err := desktop.Open(g.config(), a, nil, clpBin, func(string) {}); err != nil {
		return err
	}
	g.popover.Hide()
	return nil
}

// InstallApp runs `clp install <id>` in Terminal, where its progress and any
// password prompt are visible. The Apps tab polls until the app appears.
func (g *GUI) InstallApp(id string) error {
	if _, err := desktop.Find(id); err != nil {
		return err
	}
	return desktop.Terminal(clpBin, "install", id)
}

func (g *GUI) SetInMenu(id string, on bool) error { return desktop.SetInMenu(id, on) }

// AddApp asks for a Mac app in /Applications and adds it if it can go through the proxy.
func (g *GUI) AddApp() (string, error) {
	tr := localizer(g.UILanguage())
	path, err := g.app.Dialog.OpenFile().
		SetTitle(tr("Add app")).
		SetMessage(tr("Choose an app to open through the proxy")).
		SetButtonText(tr("Add")).
		SetDirectory("/Applications").
		CanChooseFiles(true).
		AddFilter(tr("Applications"), "*.app").
		AttachToWindow(g.details).
		PromptForSingleSelection()
	if err != nil || path == "" {
		return "", err
	}
	a, err := desktop.AddCustom(path)
	return a.ID, err
}

func (g *GUI) RemoveApp(id string) error { return desktop.RemoveCustom(id) }

// AddLauncher puts "<App> (Proxy).app" in ~/Applications and shows it in Finder, to drag to the Dock.
func (g *GUI) AddLauncher(id string) error {
	a, err := desktop.Find(id)
	if err != nil {
		return err
	}
	path, err := desktop.InstallLauncher(clpBin, a)
	if err != nil {
		return err
	}
	return run("open", "-R", path)
}

func (g *GUI) RevealApp(id string) error {
	for _, s := range desktop.List() {
		if s.ID == id && s.Path != "" {
			return run("open", "-R", s.Path)
		}
	}
	return fmt.Errorf("%s is not installed", id)
}

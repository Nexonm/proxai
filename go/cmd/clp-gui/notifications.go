package main

import (
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/wailsapp/wails/v3/pkg/services/notifications"
)

// notify sends "down" once the proxy has been broken longer than the delay,
// and "back" when it recovers. A proxy stopped on purpose is not broken.
func (g *GUI) notify(v *View) {
	g.mu.Lock()
	defer g.mu.Unlock()
	s := g.settings
	tr := localizer(s.Language)
	broken := v.Setup == "" && (v.Tone == "bad" || v.Tone == "busy" || v.Tone == "off" && v.Status.Process == nil)
	switch {
	case !broken:
		if g.downSent && s.NotifyBack {
			g.send(tr("Proxy is back"), tr("%s. Open sessions may need a retry.", v.Subtitle), "", "")
		}
		g.badSince, g.downSent = time.Time{}, false
	case g.badSince.IsZero():
		g.badSince = time.Now()
	case !g.downSent && s.NotifyDown && time.Since(g.badSince) >= time.Duration(s.NotifyDelaySec)*time.Second:
		body, category, next := v.Subtitle, catDown, ""
		if v.Banner != nil {
			body = v.Banner.Title + ". " + v.Banner.Body
			if r, ok := strings.CutPrefix(v.Banner.Action, "next:"); ok {
				category, next = catDownNext, r
			}
		}
		g.send(tr("Proxy is down: %s", v.Title), body, category, next)
		g.downSent = true
	}
}

// Notification categories: the "down" one has buttons, Open and, when there
// is another route, Try next route.
const (
	catDown     = "down"
	catDownNext = "down-next"
	actOpen     = "open"
	actNext     = "next"
)

func (g *GUI) registerNotificationCategories() {
	tr := localizer(g.UILanguage())
	open := notifications.NotificationAction{ID: actOpen, Title: tr("Open")}
	next := notifications.NotificationAction{ID: actNext, Title: tr("Try next route")}
	for _, c := range []notifications.NotificationCategory{
		{ID: catDown, Actions: []notifications.NotificationAction{open}},
		{ID: catDownNext, Actions: []notifications.NotificationAction{open, next}},
	} {
		if err := g.notifier.RegisterNotificationCategory(c); err != nil {
			fmt.Fprintf(os.Stderr, "notification category %s: %v\n", c.ID, err)
		}
	}
}

func (g *GUI) registerNotificationActions() {
	g.registerNotificationCategories()
	g.notifier.OnNotificationResponse(func(res notifications.NotificationResult) {
		if res.Error != nil {
			return
		}
		r := res.Response
		switch r.ActionIdentifier {
		case actNext:
			if route, _ := r.UserInfo["route"].(string); route != "" {
				if err := g.Up(route); err != nil {
					g.send(localizer(g.UILanguage())("Could not switch the route"), err.Error(), "", "")
				}
			}
		case actOpen, notifications.DefaultActionIdentifier:
			g.OpenDetails(notificationDetailsTab(r.ID))
		}
	})
}

// send shows a notification; category "" has no buttons, next is the route
// behind Try next route.
func (g *GUI) send(title, body, category, next string) {
	opts := notifications.NotificationOptions{ID: fmt.Sprint(time.Now().UnixNano()), Title: title, Body: body}
	var err error
	if category == "" {
		err = g.notifier.SendNotification(opts)
	} else {
		opts.CategoryID = category
		if next != "" {
			opts.Data = map[string]any{"route": next}
		}
		err = g.notifier.SendNotificationWithActions(opts)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "notification %q: %v\n", title, err)
	}
}

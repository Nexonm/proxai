package main

import (
	"encoding/json"
	"fmt"
)

const (
	languageEN = "en"
	languageRU = "ru"
)

func normalizeLanguage(value string) string {
	if value == languageRU {
		return languageRU
	}
	return languageEN
}

// The same catalog serves the local WebViews and native menus/notifications.
var russianCatalog = func() map[string]string {
	data, err := frontend.ReadFile("frontend/ru.json")
	if err != nil {
		panic(err)
	}
	var catalog map[string]string
	if err := json.Unmarshal(data, &catalog); err != nil {
		panic(err)
	}
	return catalog
}()

func localizer(languages ...string) func(string, ...any) string {
	language := languageEN
	if len(languages) > 0 {
		language = normalizeLanguage(languages[0])
	}
	return func(key string, args ...any) string {
		value := key
		if language == languageRU {
			if translated, ok := russianCatalog[key]; ok {
				value = translated
			}
		}
		if len(args) > 0 {
			return fmt.Sprintf(value, args...)
		}
		return value
	}
}

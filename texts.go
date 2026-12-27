package main

import (
	"encoding/json"
	"os"
	"strings"
)

// texts — все слова программы на двух языках: одни и те же для панели, меню и журнала.
var texts = func() map[string]map[string]string {
	data, err := webFiles.ReadFile("web/texts.json")
	if err != nil {
		panic(err)
	}
	var all map[string]map[string]string
	if err := json.Unmarshal(data, &all); err != nil {
		panic(err)
	}
	return all
}()

func say(lang, key string) string {
	if text := texts[key][lang]; text != "" {
		return text
	}
	if text := texts[key]["en"]; text != "" {
		return text
	}
	return key
}

// language выбирает язык: первым словом команды или настройкой системы.
func language(args []string) string {
	for _, arg := range args {
		if arg == "ru" || arg == "en" {
			return arg
		}
	}
	for _, name := range []string{"P2CALL_MEDIA_LANG", "LC_ALL", "LC_MESSAGES", "LANG"} {
		if value := os.Getenv(name); value != "" {
			if strings.HasPrefix(value, "ru") || strings.HasPrefix(value, "be") || strings.HasPrefix(value, "uk") {
				return "ru"
			}
			return "en"
		}
	}
	return "en"
}

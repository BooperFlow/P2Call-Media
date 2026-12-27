package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"time"
)

// desktop — запуск двойным щелчком: открываем панель в браузере. Если программа уже работает,
// просто показываем её.
func desktop(background bool) error {
	dir := dataDir()
	if door, err := readDoor(dir); err == nil && alive(door) {
		if !background {
			show(door.page())
		}
		return nil
	}
	return serve(dir, true, func(app *App) {
		page := Door{app.address, app.token}.page()
		if !background {
			show(page)
		}
	})
}

func alive(door Door) bool {
	ask, err := http.NewRequest(http.MethodGet, "http://"+door.Address+"/api/state", nil)
	if err != nil {
		return false
	}
	ask.Header.Set("Authorization", "Bearer "+door.Token)
	got, err := (&http.Client{Timeout: 2 * time.Second}).Do(ask)
	if err != nil {
		return false
	}
	defer got.Body.Close()
	var state State
	return got.StatusCode == http.StatusOK && json.NewDecoder(got.Body).Decode(&state) == nil && state.Desk != nil
}

func show(page string) {
	if os.Getenv("P2CALL_MEDIA_TEST") != "" {
		return
	}
	var open *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		open = exec.Command("rundll32", "url.dll,FileProtocolHandler", page)
	case "darwin":
		open = exec.Command("open", page)
	default:
		open = exec.Command("xdg-open", page)
	}
	if err := open.Start(); err != nil {
		fmt.Println(page)
		return
	}
	go open.Wait()
}

package client

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"time"
)

const instanceFileName = "instance.json"

type instanceInfo struct {
	PID     int    `json:"pid"`
	Port    int    `json:"port"`
	URL     string `json:"url"`
	Token   string `json:"token"`
	Version string `json:"version"`
}

func ResolveDataDir(dataDir string) (string, error) {
	if dataDir == "" {
		cfgDir, err := os.UserConfigDir()
		if err != nil {
			home, _ := os.UserHomeDir()
			cfgDir = filepath.Join(home, ".config")
		}
		dataDir = filepath.Join(cfgDir, "agy-remote")
	}
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return "", err
	}
	return dataDir, nil
}

// CheckExistingInstance probes instance.json in dataDir and returns the running
// instance's launch URL if it responds to /api/ping on loopback.
func CheckExistingInstance(dataDir string) (string, bool) {
	raw, err := os.ReadFile(filepath.Join(dataDir, instanceFileName))
	if err != nil {
		return "", false
	}
	var inst instanceInfo
	if err := json.Unmarshal(raw, &inst); err != nil || inst.Port <= 0 || inst.URL == "" || inst.Token == "" {
		return "", false
	}
	hc := &http.Client{Timeout: 600 * time.Millisecond}
	resp, err := hc.Get(fmt.Sprintf("http://127.0.0.1:%d/api/ping?t=%s", inst.Port, inst.Token))
	if err != nil {
		return "", false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", false
	}
	var body struct {
		OK bool `json:"ok"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil || !body.OK {
		return "", false
	}
	return inst.URL, true
}

func (a *App) writeInstanceFile(launchURL string) {
	p := filepath.Join(a.DataDir(), instanceFileName)
	b, err := json.Marshal(instanceInfo{
		PID:     os.Getpid(),
		Port:    a.listenPort,
		URL:     launchURL,
		Token:   a.launchToken,
		Version: ClientVersion,
	})
	if err != nil {
		return
	}
	tmp := p + ".tmp." + randomHex(4)
	if err := os.WriteFile(tmp, b, 0o600); err == nil {
		_ = os.Rename(tmp, p)
	}
}

func (a *App) removeInstanceFile() {
	p := filepath.Join(a.DataDir(), instanceFileName)
	raw, err := os.ReadFile(p)
	if err != nil {
		return
	}
	var inst instanceInfo
	if err := json.Unmarshal(raw, &inst); err != nil {
		return
	}
	if inst.PID == os.Getpid() && inst.Port == a.listenPort {
		_ = os.Remove(p)
	}
}

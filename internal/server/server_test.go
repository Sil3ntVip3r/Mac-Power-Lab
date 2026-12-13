package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Sil3ntVip3r/Mac-Power-Lab/internal/config"
	"github.com/Sil3ntVip3r/Mac-Power-Lab/internal/model"
	"github.com/Sil3ntVip3r/Mac-Power-Lab/internal/version"
)

func TestLoopbackTokenAPI(t *testing.T) {
	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	tokenFile := filepath.Join(cfg.DataDir, "token")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Serve(ctx, "127.0.0.1:0", tokenFile, NewEngine(cfg), false) }()
	client := &http.Client{Transport: &http.Transport{}, Timeout: 5 * time.Second}
	defer func() {
		// Unused parallel dials can leave the server waiting for a first header.
		client.CloseIdleConnections()
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(5 * time.Second):
			t.Error("server did not stop")
		}
	}()

	drainAndClose := func(resp *http.Response) {
		t.Helper()
		_, err := io.Copy(io.Discard, resp.Body)
		if err := errors.Join(err, resp.Body.Close()); err != nil {
			t.Error(err)
		}
	}
	decode := func(resp *http.Response, dst any) {
		t.Helper()
		defer drainAndClose(resp)
		if err := json.NewDecoder(resp.Body).Decode(dst); err != nil {
			t.Fatal(err)
		}
	}

	addressFile := tokenFile + ".address"
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(addressFile); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	addressBytes, err := os.ReadFile(addressFile)
	if err != nil {
		t.Fatal(err)
	}
	tokenBytes, err := os.ReadFile(tokenFile)
	if err != nil {
		t.Fatal(err)
	}
	base := "http://" + strings.TrimSpace(string(addressBytes))
	resp, err := client.Get(base + "/health")
	if err != nil {
		t.Fatal(err)
	}
	drainAndClose(resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("health=%d", resp.StatusCode)
	}
	req, _ := http.NewRequest(http.MethodGet, base+"/status", nil)
	resp, err = client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	drainAndClose(resp)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthorized=%d", resp.StatusCode)
	}
	req, _ = http.NewRequest(http.MethodGet, base+"/status", nil)
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(tokenBytes)))
	resp, err = client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var status model.Status
	decode(resp, &status)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("authorized=%d", resp.StatusCode)
	}
	if status.Schema != version.StatusSchema || strings.TrimSpace(status.Version) == "" {
		t.Fatalf("status identity schema=%q version=%q", status.Schema, status.Version)
	}

	authHeader := "Bearer " + strings.TrimSpace(string(tokenBytes))

	req, _ = http.NewRequest(http.MethodGet, base+"/settings", nil)
	req.Header.Set("Authorization", authHeader)
	resp, err = client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var runtimeSettings model.RuntimeSettings
	decode(resp, &runtimeSettings)
	if resp.StatusCode != http.StatusOK || runtimeSettings.Profile != config.ProfileDefault {
		t.Fatalf("settings status=%d value=%+v", resp.StatusCode, runtimeSettings)
	}

	req, _ = http.NewRequest(http.MethodGet, base+"/settings/profiles", nil)
	req.Header.Set("Authorization", authHeader)
	resp, err = client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var profiles []config.ProfileDefinition
	decode(resp, &profiles)
	if resp.StatusCode != http.StatusOK || len(profiles) != 6 {
		t.Fatalf("profiles status=%d entries=%d", resp.StatusCode, len(profiles))
	}

	invalidSettings := bytes.NewBufferString(`{"schema":"macpowerlab.runtime_settings.v1","unexpected":true}`)
	req, _ = http.NewRequest(http.MethodPut, base+"/settings", invalidSettings)
	req.Header.Set("Authorization", authHeader)
	req.Header.Set("Content-Type", "application/json")
	resp, err = client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	drainAndClose(resp)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("invalid settings status=%d", resp.StatusCode)
	}

	balanced, err := config.SettingsForProfile(config.ProfileBalanced)
	if err != nil {
		t.Fatal(err)
	}
	settingsPayload, err := json.Marshal(balanced)
	if err != nil {
		t.Fatal(err)
	}
	req, _ = http.NewRequest(http.MethodPut, base+"/settings", bytes.NewReader(settingsPayload))
	req.Header.Set("Authorization", authHeader)
	req.Header.Set("Content-Type", "application/json")
	resp, err = client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	drainAndClose(resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("valid settings status=%d", resp.StatusCode)
	}
	loaded, found, err := config.LoadRuntimeSettings(cfg.DataDir)
	if err != nil || !found || loaded.Profile != config.ProfileBalanced {
		t.Fatalf("persisted settings=%+v found=%t err=%v", loaded, found, err)
	}

	req, _ = http.NewRequest(http.MethodGet, base+"/benchmarks", nil)
	req.Header.Set("Authorization", authHeader)
	resp, err = client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var catalog []map[string]any
	decode(resp, &catalog)
	if resp.StatusCode != http.StatusOK || len(catalog) < 10 {
		t.Fatalf("benchmark catalog status=%d entries=%d", resp.StatusCode, len(catalog))
	}

	payload := []byte(`{"name":"custom","custom":{"display_name":"Test","required_power_source":"any","cpu":false,"gpu":false,"memory":false,"gpu_profile":"high","memory_mb":0,"workload_seconds":60,"baseline_seconds":0,"cooldown_seconds":0}}`)
	req, _ = http.NewRequest(http.MethodPost, base+"/benchmark/start", bytes.NewReader(payload))
	req.Header.Set("Authorization", authHeader)
	req.Header.Set("Content-Type", "application/json")
	resp, err = client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	drainAndClose(resp)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("invalid custom status=%d", resp.StatusCode)
	}

	// Exercise handlers concurrently. The v1.2 implementation shared the
	// Serve-local err variable across handlers and raced here under -race.
	var wait sync.WaitGroup
	requestErrors := make(chan error, 80)
	for i := 0; i < 40; i++ {
		wait.Add(2)
		go func() {
			defer wait.Done()
			req, _ := http.NewRequest(http.MethodGet, base+"/status", nil)
			req.Header.Set("Authorization", authHeader)
			response, requestErr := client.Do(req)
			if requestErr != nil {
				requestErrors <- requestErr
				return
			}
			drainAndClose(response)
			if response.StatusCode != http.StatusOK {
				requestErrors <- fmt.Errorf("status endpoint returned %d", response.StatusCode)
			}
		}()
		go func() {
			defer wait.Done()
			body := bytes.NewBufferString(`{"name":"custom","unexpected":true}`)
			req, _ := http.NewRequest(http.MethodPost, base+"/benchmark/start", body)
			req.Header.Set("Authorization", authHeader)
			req.Header.Set("Content-Type", "application/json")
			response, requestErr := client.Do(req)
			if requestErr != nil {
				requestErrors <- requestErr
				return
			}
			drainAndClose(response)
			if response.StatusCode != http.StatusBadRequest {
				requestErrors <- fmt.Errorf("invalid benchmark returned %d", response.StatusCode)
			}
		}()
	}
	wait.Wait()
	close(requestErrors)
	for requestErr := range requestErrors {
		t.Error(requestErr)
	}
}

func TestRequireLoopbackListener(t *testing.T) {
	if err := requireLoopbackListener(&net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 1}); err != nil {
		t.Fatal(err)
	}
	if err := requireLoopbackListener(&net.TCPAddr{IP: net.ParseIP("0.0.0.0"), Port: 1}); err == nil {
		t.Fatal("expected wildcard address rejection")
	}
}

func TestServeDiscoveryFilesHaveSingleOwner(t *testing.T) {
	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	tokenFile := filepath.Join(cfg.DataDir, "api.token")
	addressFile := tokenFile + ".address"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	stopped := false
	go func() {
		done <- Serve(ctx, "127.0.0.1:0", tokenFile, NewEngine(cfg), false)
	}()
	defer func() {
		if stopped {
			return
		}
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("first server shutdown: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Error("first server did not stop")
		}
	}()

	waitForFile(t, addressFile)
	originalToken, err := os.ReadFile(tokenFile)
	if err != nil {
		t.Fatal(err)
	}
	originalAddress, err := os.ReadFile(addressFile)
	if err != nil {
		t.Fatal(err)
	}

	err = Serve(context.Background(), "127.0.0.1:0", tokenFile, NewEngine(cfg), false)
	if !errors.Is(err, errDiscoveryInUse) {
		t.Fatalf("second server error=%v", err)
	}
	assertFileContents(t, tokenFile, originalToken)
	assertFileContents(t, addressFile, originalAddress)

	cancel()
	select {
	case err := <-done:
		stopped = true
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("first server did not stop")
	}
	for _, path := range []string{tokenFile, addressFile} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("owned discovery file remained after shutdown: %s: %v", filepath.Base(path), err)
		}
	}
}

func TestServeListenFailurePreservesExistingDiscoveryFiles(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	tokenFile := filepath.Join(cfg.DataDir, "api.token")
	addressFile := tokenFile + ".address"
	staleToken := []byte("previous-token\n")
	staleAddress := []byte("127.0.0.1:1\n")
	if err := os.WriteFile(tokenFile, staleToken, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(addressFile, staleAddress, 0o600); err != nil {
		t.Fatal(err)
	}

	err = Serve(context.Background(), listener.Addr().String(), tokenFile, NewEngine(cfg), false)
	if err == nil {
		t.Fatal("expected occupied listener address to fail")
	}
	assertFileContents(t, tokenFile, staleToken)
	assertFileContents(t, addressFile, staleAddress)
}

func TestServeCleanupPreservesReplacedDiscoveryFile(t *testing.T) {
	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	tokenFile := filepath.Join(cfg.DataDir, "api.token")
	addressFile := tokenFile + ".address"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- Serve(ctx, "127.0.0.1:0", tokenFile, NewEngine(cfg), false)
	}()
	waitForFile(t, addressFile)

	replacement, err := os.ReadFile(tokenFile)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	replacementPath := tokenFile + ".replacement"
	if err := os.WriteFile(replacementPath, replacement, 0o600); err != nil {
		cancel()
		t.Fatal(err)
	}
	if err := os.Rename(replacementPath, tokenFile); err != nil {
		cancel()
		t.Fatal(err)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("server did not stop")
	}

	assertFileContents(t, tokenFile, replacement)
	if _, err := os.Stat(addressFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("owned address file remained: %v", err)
	}
}

func waitForFile(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", filepath.Base(path))
}

func assertFileContents(t *testing.T, path string, expected []byte) {
	t.Helper()
	actual, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(actual, expected) {
		t.Fatalf("%s contents changed", filepath.Base(path))
	}
}

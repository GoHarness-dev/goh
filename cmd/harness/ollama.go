package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Sanidhya14321/goh/internal/core"
	"github.com/Sanidhya14321/goh/internal/platform"
	"github.com/Sanidhya14321/goh/internal/provider"
	"github.com/Sanidhya14321/goh/internal/tui"
)

// ollamaOff and ollamaEmpty are the two states goh can fix after asking:
// the server is not running, or it has no model yet.
type (
	ollamaOff   string
	ollamaEmpty string
)

func (e ollamaOff) Error() string   { return string(e) }
func (e ollamaEmpty) Error() string { return string(e) }

// withOllama runs work and, when it stops because Ollama is off or has no
// model, offers to start it or to download one and runs work again. Each is
// offered once. A declined offer is tui.ErrCancelled.
func withOllama(backdrop string, work func() error) error {
	started, downloaded := false, false
	for {
		err := work()
		var off ollamaOff
		var empty ollamaEmpty
		switch {
		case errors.As(err, &off) && !started:
			started, err = true, offerOllamaStart(backdrop)
		case errors.As(err, &empty) && !downloaded:
			downloaded, err = true, offerOllamaModel(backdrop)
		default:
			return err
		}
		if err != nil {
			return err
		}
	}
}

// findOllama returns the installed Ollama program. Apps started from a
// desktop often lack the package manager's folders in PATH.
func findOllama() (string, error) {
	if path, err := exec.LookPath("ollama"); err == nil {
		return path, nil
	}
	places := []string{"/opt/homebrew/bin/ollama", "/usr/local/bin/ollama", "/Applications/Ollama.app/Contents/Resources/ollama"}
	if runtime.GOOS == "windows" {
		places = []string{filepath.Join(os.Getenv("LOCALAPPDATA"), "Programs", "Ollama", "ollama.exe")}
	}
	for _, path := range places {
		if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() {
			return path, nil
		}
	}
	return "", errors.New("Ollama is not installed on this computer; get it at https://ollama.com/download and choose Ollama again")
}

func offerOllamaStart(backdrop string) error {
	path, err := findOllama()
	if err != nil {
		return err
	}
	choice, chosen, err := tui.SelectOptionFrom("Ollama is installed but not running. Start it?", "yes", []tui.Option{
		{Value: "yes", Label: "Start Ollama", Description: "Runs " + path + " serve; it stays on after goh closes"},
		{Value: "no", Label: "Not now", Description: "Nothing is started"},
	}, backdrop, "", "")
	if err != nil {
		return err
	}
	if !chosen || choice != "yes" {
		return tui.ErrCancelled
	}
	p, _ := core.FindPreset("ollama")
	return tui.WithProgress("Starting Ollama", backdrop, func(ctx context.Context) error { return startOllama(ctx, path, p) })
}

// startOllama starts the server at p's address and waits until it answers.
// It goes on after goh exits; only a start that fails or is cancelled is
// stopped again.
func startOllama(ctx context.Context, path string, p core.ProviderPreset) error {
	address, err := url.Parse(p.BaseURL)
	if err != nil {
		return err
	}
	settings, err := core.UserConfigPath()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(settings), 0o700); err != nil {
		return err
	}
	logPath := filepath.Join(filepath.Dir(settings), "ollama.log")
	log, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC|platform.NoFollow, 0o600)
	if err != nil {
		return err
	}
	defer log.Close()
	cmd := exec.Command(path, "serve")
	cmd.Stdout, cmd.Stderr = log, log
	// goh connects to p's address, whatever OLLAMA_HOST says here.
	cmd.Env = append(os.Environ(), "OLLAMA_HOST="+address.Host)
	if os.Getenv("OLLAMA_CONTEXT_LENGTH") == "" {
		// Ollama's own default can be too small for goh's instructions.
		cmd.Env = append(cmd.Env, "OLLAMA_CONTEXT_LENGTH="+strconv.Itoa(p.Window))
	}
	platform.NewGroup(cmd) // closing the terminal does not stop it
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("could not start Ollama: %w", err)
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	for {
		if !refused(address.Host) {
			return nil
		}
		select {
		case err := <-exited:
			return fmt.Errorf("Ollama stopped right after starting (%v): %s", err, lastLine(logPath))
		case <-ctx.Done():
			_ = platform.KillGroup(cmd.Process.Pid)
			return errors.New("Ollama did not answer within 30 seconds and was stopped; its log is " + logPath)
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// refused reports whether nothing listens at host.
func refused(host string) bool {
	conn, err := net.DialTimeout("tcp", host, time.Second)
	if err != nil {
		return platform.ConnectionRefused(err)
	}
	conn.Close()
	return false
}

func lastLine(path string) string {
	data, _ := os.ReadFile(path)
	data = bytes.TrimSpace(data)
	line := string(data[bytes.LastIndexByte(data, '\n')+1:])
	return line[:min(len(line), 300)]
}

func offerOllamaModel(backdrop string) error {
	p, _ := core.FindPreset("ollama")
	name := ""
	ok, err := tui.EditSettings("Download a model for Ollama",
		"Ollama is running but has no models yet. Find one that supports tools at https://ollama.com/search?c=tools, type its name and press Enter to download it. Esc goes back.",
		[]tui.SettingsField{{Label: "Model name", Help: "As ollama.com writes it: name or name:size. Models take several GB of disk space."}}, false,
		func(f []tui.SettingsField) error {
			name = strings.TrimSpace(f[0].Value)
			if name == "" || len(name) > 256 || strings.ContainsAny(name, " \t\r\n\x00") {
				return errors.New("type one model name, without spaces")
			}
			return nil
		})
	if err != nil {
		return err
	}
	if !ok {
		return tui.ErrCancelled
	}
	var progress atomic.Value
	progress.Store("")
	return tui.WithProgressDetail("Downloading "+name, backdrop, func() string { return progress.Load().(string) }, func(ctx context.Context) error {
		return pullModel(ctx, p, name, func(s string) { progress.Store(s) })
	})
}

// pullModel downloads name through the running server and reports how far it
// is. Ollama keeps a cancelled download's parts and resumes them.
func pullModel(ctx context.Context, p core.ProviderPreset, name string, report func(string)) error {
	body, err := json.Marshal(map[string]any{"model": name, "stream": true})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimSuffix(p.BaseURL, "/v1")+"/api/pull", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("could not download %s: %w", name, err)
	}
	defer resp.Body.Close()
	type part struct{ done, total int64 }
	parts := map[string]part{}
	lines := bufio.NewScanner(io.LimitReader(resp.Body, 256<<20))
	lines.Buffer(nil, 1<<20)
	for lines.Scan() {
		var v struct {
			Status, Digest, Error string
			Total, Completed      int64
		}
		if json.Unmarshal(lines.Bytes(), &v) != nil {
			continue
		}
		if v.Error != "" {
			return fmt.Errorf("Ollama could not download %s: %s", name, v.Error)
		}
		if v.Status == "success" {
			return nil
		}
		if v.Digest == "" || v.Total <= 0 {
			continue
		}
		parts[v.Digest] = part{v.Completed, v.Total}
		var sum part
		for _, x := range parts {
			sum.done, sum.total = sum.done+x.done, sum.total+x.total
		}
		report(fmt.Sprintf("%.1f of %.1f GB", float64(sum.done)/1e9, float64(sum.total)/1e9))
	}
	if err := lines.Err(); err != nil {
		return fmt.Errorf("the download of %s was interrupted (%w); try again to resume it", name, err)
	}
	return fmt.Errorf("the download of %s ended early (HTTP %d); try again to resume it", name, resp.StatusCode)
}

// prepareOllama offers to start Ollama when new chats use it and it is off.
// notice says what is wrong when the chat's model is not installed, which
// the first message would only report as a failed request.
func prepareOllama() (declined bool, notice string, err error) {
	_, _, cfg, err := userSettings()
	if err != nil {
		return false, "", nil // opening the chat reports it
	}
	p, _ := core.FindPreset("ollama")
	address, err := url.Parse(p.BaseURL)
	if err != nil {
		return false, "", err
	}
	for _, e := range cfg.Providers() {
		if !e.Active || e.Preset != p.ID {
			continue
		}
		if refused(address.Host) {
			err := offerOllamaStart("")
			if errors.Is(err, tui.ErrCancelled) {
				return true, "", nil
			}
			if err != nil {
				return true, "", err
			}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		models, err := checkRoute(ctx, e.Route(cfg), "", p)
		return false, missingModel(e.Model, models, err), nil
	}
	return false, "", nil
}

func missingModel(model string, models []provider.ModelInfo, err error) string {
	var empty ollamaEmpty
	if errors.As(err, &empty) {
		return "Ollama is running but has no models. Type /models to download one."
	}
	if err != nil {
		return "" // the chat reports it
	}
	for _, m := range models {
		if m.ID == model {
			return ""
		}
	}
	return "Ollama no longer has " + model + ". Type /models to choose another model."
}

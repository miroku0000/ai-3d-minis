package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

type octoPrinter struct {
	cfg     PrintConfig
	client  *http.Client
	jobPath string
	active  bool
}

func newOcto(c PrintConfig) *octoPrinter { return &octoPrinter{cfg: c, client: printerHTTPClient} }
func (o *octoPrinter) Name() string      { return "octoprint" }
func (o *octoPrinter) Close() error      { return nil }
func (o *octoPrinter) request(ctx context.Context, method, path, contentType string, body io.Reader) (*http.Response, error) {
	base, err := url.Parse(o.cfg.OctoEndpoint)
	if err != nil || base.Host == "" || (base.Scheme != "http" && base.Scheme != "https") {
		return nil, fmt.Errorf("invalid OctoPrint HTTP(S) endpoint")
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(o.cfg.OctoEndpoint, "/")+path, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-Api-Key", os.Getenv(o.cfg.KeyEnv))
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	// Never forward an API key through redirects.
	client := *o.client
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return fmt.Errorf("OctoPrint redirect refused") }
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return nil, fmt.Errorf("OctoPrint %s HTTP %d: %s", path, resp.StatusCode, b)
	}
	return resp, nil
}
func (o *octoPrinter) get(ctx context.Context, path string, target any) error {
	resp, err := o.request(ctx, "GET", path, "", nil)
	if err != nil {
		return err
	}
	return decodeResponse(resp, target)
}
func (o *octoPrinter) post(ctx context.Context, path string, value any) error {
	b, err := json.Marshal(value)
	if err != nil {
		return err
	}
	resp, err := o.request(ctx, "POST", path, "application/json", bytes.NewReader(b))
	if err != nil {
		return err
	}
	resp.Body.Close()
	return nil
}

type octoJob struct {
	State string `json:"state"`
	Job   struct {
		File struct {
			Path   string `json:"path"`
			Name   string `json:"name"`
			Origin string `json:"origin"`
		} `json:"file"`
	} `json:"job"`
	Progress struct {
		Completion *float64 `json:"completion"`
	} `json:"progress"`
}

func (o *octoPrinter) Ready(ctx context.Context) error {
	var p struct {
		State struct {
			Text  string          `json:"text"`
			Flags map[string]bool `json:"flags"`
		} `json:"state"`
	}
	if err := o.get(ctx, "/api/printer", &p); err != nil {
		return err
	}
	flags := p.State.Flags
	if !flags["operational"] || !flags["ready"] {
		return fmt.Errorf("printer is disconnected or not ready: %s", p.State.Text)
	}
	for _, k := range []string{"printing", "paused", "pausing", "resuming", "cancelling", "finishing", "error", "closedOrError"} {
		if flags[k] {
			return fmt.Errorf("printer is busy or in error: %s", p.State.Text)
		}
	}
	var j octoJob
	if err := o.get(ctx, "/api/job", &j); err != nil {
		return err
	}
	if j.State != "Operational" {
		return fmt.Errorf("printer job state is %q, expected Operational", j.State)
	}
	return nil
}
func (o *octoPrinter) Print(ctx context.Context, gcode string, progress Progress) error {
	if err := o.Ready(ctx); err != nil {
		return err
	}
	// Stream the multipart upload rather than retaining potentially huge G-code in RAM.
	file, err := os.Open(gcode)
	if err != nil {
		return err
	}
	defer file.Close()
	reader, writer := io.Pipe()
	form := multipart.NewWriter(writer)
	go func() {
		part, err := form.CreateFormFile("file", "minis-"+time.Now().UTC().Format("20060102T150405.000000000")+".gcode")
		if err == nil {
			_, err = io.Copy(part, file)
		}
		if err == nil {
			err = form.WriteField("select", "false")
		}
		if err == nil {
			err = form.WriteField("print", "false")
		}
		if err == nil {
			err = form.Close()
		}
		writer.CloseWithError(err)
	}()
	resp, err := o.request(ctx, "POST", "/api/files/local", form.FormDataContentType(), reader)
	reader.Close()
	if err != nil {
		return err
	}
	var uploaded struct {
		Files struct {
			Local struct {
				Path string `json:"path"`
			} `json:"local"`
		} `json:"files"`
	}
	if err = decodeResponse(resp, &uploaded); err != nil {
		return err
	}
	o.jobPath = uploaded.Files.Local.Path
	if o.jobPath == "" {
		return fmt.Errorf("OctoPrint upload did not return a local file path")
	}
	if err = o.Ready(ctx); err != nil {
		return err
	}
	path := "/api/files/local/" + escapePath(o.jobPath)
	if err = o.post(ctx, path, map[string]any{"command": "select", "print": false}); err != nil {
		return err
	}
	var selected octoJob
	if err = o.get(ctx, "/api/job", &selected); err != nil {
		return err
	}
	if selected.Job.File.Path != o.jobPath || selected.Job.File.Origin != "local" {
		return fmt.Errorf("selected OctoPrint file changed; refusing start")
	}
	start := time.Now()
	o.active = true
	if err = o.post(ctx, "/api/job", map[string]string{"command": "start"}); err != nil {
		return err
	}
	poll, _ := time.ParseDuration(o.cfg.Poll)
	ticker := time.NewTicker(poll)
	defer ticker.Stop()
	var idleSince time.Time
	for {
		var job octoJob
		if err = o.get(ctx, "/api/job", &job); err != nil {
			return err
		}
		if job.Job.File.Path != o.jobPath || job.Job.File.Origin != "local" {
			return fmt.Errorf("OctoPrint job changed during monitoring")
		}
		if job.Progress.Completion != nil {
			progress(*job.Progress.Completion, job.State)
		}
		switch job.State {
		case "Operational":
			var history struct {
				Prints struct {
					Last struct {
						Success bool  `json:"success"`
						Date    int64 `json:"date"`
					} `json:"last"`
				} `json:"prints"`
			}
			if err = o.get(ctx, path, &history); err != nil {
				return err
			}
			if history.Prints.Last.Date >= start.Unix() {
				if history.Prints.Last.Success {
					o.active = false
					progress(100, "completed")
					return nil
				}
				return fmt.Errorf("OctoPrint recorded an unsuccessful/cancelled print")
			}
			if idleSince.IsZero() {
				idleSince = time.Now()
			}
			if time.Since(idleSince) > 15*time.Second {
				return fmt.Errorf("OctoPrint returned idle without a successful print record; outcome unverified")
			}
		case "Printing", "Starting", "Finishing", "Paused", "Pausing", "Resuming":
			idleSince = time.Time{}
		default:
			return fmt.Errorf("OctoPrint stopped in state %q", job.State)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}
func escapePath(path string) string {
	parts := strings.Split(path, "/")
	for i := range parts {
		parts[i] = url.PathEscape(parts[i])
	}
	return strings.Join(parts, "/")
}
func (o *octoPrinter) Cancel(ctx context.Context) error {
	if !o.active {
		return nil
	}
	var j octoJob
	if err := o.get(ctx, "/api/job", &j); err != nil {
		return err
	}
	if j.Job.File.Path != o.jobPath || j.Job.File.Origin != "local" {
		return fmt.Errorf("refusing to cancel a different OctoPrint job")
	}
	if j.State == "Operational" {
		o.active = false
		return nil
	}
	if err := o.post(ctx, "/api/job", map[string]string{"command": "cancel"}); err != nil {
		return err
	}
	o.active = false
	return nil
}

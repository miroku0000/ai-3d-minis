package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

type gradio struct {
	c      Config
	client *http.Client
}

func (g gradio) api(path string) string {
	return strings.TrimRight(g.c.Endpoint, "/") + strings.TrimRight("/"+strings.Trim(g.c.APIPrefix, "/"), "/") + "/" + strings.TrimLeft(path, "/")
}
func (g gradio) request(ctx context.Context, method, endpoint, contentType string, body io.Reader) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return nil, err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := g.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("generator HTTP request: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return nil, fmt.Errorf("generator %s: HTTP %d: %s", req.URL.Path, resp.StatusCode, b)
	}
	return resp, nil
}
func decodeResponse(resp *http.Response, target any) error {
	defer resp.Body.Close()
	return json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(target)
}
func (g gradio) upload(ctx context.Context, path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	if info, err := file.Stat(); err != nil {
		return "", err
	} else if info.Size() > 32<<20 {
		return "", fmt.Errorf("reference exceeds 32 MiB upload limit")
	}
	var body bytes.Buffer
	w := multipart.NewWriter(&body)
	part, err := w.CreateFormFile("files", filepath.Base(path))
	if err != nil {
		return "", err
	}
	if _, err = io.Copy(part, io.LimitReader(file, 32<<20)); err != nil {
		return "", err
	}
	if err = w.Close(); err != nil {
		return "", err
	}
	resp, err := g.request(ctx, "POST", g.api("upload"), w.FormDataContentType(), &body)
	if err != nil {
		return "", err
	}
	var paths []string
	if err = decodeResponse(resp, &paths); err != nil {
		return "", err
	}
	if len(paths) != 1 {
		return "", fmt.Errorf("Gradio upload returned %d files", len(paths))
	}
	return paths[0], nil
}
func replaceReference(value any, file any) any {
	switch v := value.(type) {
	case string:
		if v == "$reference" {
			return file
		}
	case []any:
		r := make([]any, len(v))
		for i, x := range v {
			r[i] = replaceReference(x, file)
		}
		return r
	case map[string]any:
		r := map[string]any{}
		for k, x := range v {
			r[k] = replaceReference(x, file)
		}
		return r
	}
	return value
}
func (g gradio) data(ctx context.Context, uploaded string) ([]any, error) {
	file := map[string]any{"path": uploaded, "meta": map[string]string{"_type": "gradio.FileData"}}
	if len(g.c.Data) > 0 {
		return replaceReference(g.c.Data, file).([]any), nil
	}
	resp, err := g.request(ctx, "GET", g.api("info"), "", nil)
	if err != nil {
		return nil, err
	}
	var info struct {
		Named map[string]struct {
			Parameters []struct {
				Name       string `json:"parameter_name"`
				HasDefault bool   `json:"parameter_has_default"`
				Default    any    `json:"parameter_default"`
			} `json:"parameters"`
		} `json:"named_endpoints"`
	}
	if err = decodeResponse(resp, &info); err != nil {
		return nil, err
	}
	endpoint, ok := info.Named["/"+strings.Trim(g.c.APIName, "/")]
	if !ok {
		return nil, fmt.Errorf("shape endpoint %q absent from Gradio info; check --api-name or configure gradio_data for this pack", g.c.APIName)
	}
	data := []any{}
	hasImage := false
	aliases := map[string]string{"num_steps": "steps", "cfg_scale": "guidance_scale"}
	for _, p := range endpoint.Parameters {
		name := p.Name
		if alias, ok := aliases[name]; ok {
			name = alias
		}
		var v any
		switch name {
		case "image":
			v = file
			hasImage = true
		case "caption", "mv_image_front", "mv_image_back", "mv_image_left", "mv_image_right":
			v = nil
		default:
			var found bool
			v, found = g.c.Parameters[name]
			if !found {
				if !p.HasDefault {
					return nil, fmt.Errorf("unknown required Gradio parameter %q: configure generator_parameters or gradio_data", p.Name)
				}
				v = p.Default
			}
		}
		data = append(data, v)
	}
	if !hasImage {
		return nil, fmt.Errorf("Gradio shape endpoint has no image parameter; configure gradio_data using $reference")
	}
	return data, nil
}
func readEvents(r io.Reader) ([]any, error) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64*1024), 16<<20)
	event := ""
	var data []string
	dispatch := func() ([]any, bool, error) {
		if event == "error" {
			return nil, true, fmt.Errorf("Gradio generation error: %s", strings.Join(data, "\n"))
		}
		if event == "complete" {
			var values []any
			err := json.Unmarshal([]byte(strings.Join(data, "\n")), &values)
			return values, true, err
		}
		return nil, false, nil
	}
	for scanner.Scan() {
		line := strings.TrimSuffix(scanner.Text(), "\r")
		if line == "" {
			if result, done, err := dispatch(); done {
				return result, err
			}
			event = ""
			data = nil
			continue
		}
		if v, ok := strings.CutPrefix(line, "event:"); ok {
			event = strings.TrimSpace(v)
		}
		if v, ok := strings.CutPrefix(line, "data:"); ok {
			data = append(data, strings.TrimPrefix(v, " "))
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	if result, done, err := dispatch(); done {
		return result, err
	}
	return nil, fmt.Errorf("Gradio stream ended without a complete event")
}
func meshFile(value any) (string, string) {
	switch v := value.(type) {
	case map[string]any:
		if inner, ok := v["value"]; ok {
			if u, p := meshFile(inner); u != "" || p != "" {
				return u, p
			}
		}
		p, _ := v["path"].(string)
		u, _ := v["url"].(string)
		candidate := p
		if candidate == "" {
			candidate = u
		}
		if validMesh(candidate) {
			return u, p
		}
	case []any:
		for _, x := range v {
			if u, p := meshFile(x); u != "" || p != "" {
				return u, p
			}
		}
	case string:
		if validMesh(v) {
			return "", v
		}
	}
	return "", ""
}
func validMesh(path string) bool {
	if u, err := url.Parse(path); err == nil && u.Scheme != "" {
		path = u.Path
	}
	switch strings.ToLower(filepath.Ext(path)) {
	case ".glb", ".obj", ".stl":
		return true
	}
	return false
}
func (g gradio) generate(ctx context.Context, reference, dir string) (string, []any, error) {
	base, err := url.Parse(g.c.Endpoint)
	if err != nil || base.Host == "" || (base.Scheme != "http" && base.Scheme != "https") {
		return "", nil, fmt.Errorf("endpoint must be an HTTP(S) URL")
	}
	uploaded, err := g.upload(ctx, reference)
	if err != nil {
		return "", nil, err
	}
	data, err := g.data(ctx, uploaded)
	if err != nil {
		return "", nil, err
	}
	payload, err := json.Marshal(map[string]any{"data": data})
	if err != nil {
		return "", nil, err
	}
	call := g.api("call/" + url.PathEscape(strings.Trim(g.c.APIName, "/")))
	resp, err := g.request(ctx, "POST", call, "application/json", bytes.NewReader(payload))
	if err != nil {
		return "", nil, err
	}
	var event struct {
		ID string `json:"event_id"`
	}
	if err = decodeResponse(resp, &event); err != nil {
		return "", nil, err
	}
	if event.ID == "" {
		return "", nil, fmt.Errorf("Gradio did not return event_id")
	}
	resp, err = g.request(ctx, "GET", call+"/"+url.PathEscape(event.ID), "", nil)
	if err != nil {
		return "", nil, err
	}
	outputs, err := readEvents(resp.Body)
	resp.Body.Close()
	if err != nil {
		return "", nil, err
	}
	download, remote := meshFile(outputs)
	if download == "" && remote == "" {
		return "", outputs, fmt.Errorf("Gradio result has no GLB/OBJ/STL FileData")
	}
	if download == "" {
		download = g.api("file=" + url.PathEscape(remote))
	}
	u, err := url.Parse(download)
	if err != nil {
		return "", outputs, err
	}
	u = base.ResolveReference(u)
	if u.Scheme != base.Scheme || u.Host != base.Host {
		return "", outputs, fmt.Errorf("refusing mesh download outside configured local generator origin: %s", u.Host)
	}
	// Do not follow cross-origin redirects for local-only mesh retrieval.
	client := *g.client
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if req.URL.Host != base.Host || req.URL.Scheme != base.Scheme {
			return fmt.Errorf("cross-origin mesh redirect refused")
		}
		if len(via) >= 10 {
			return fmt.Errorf("too many redirects")
		}
		return nil
	}
	downloader := g
	downloader.client = &client
	resp, err = downloader.request(ctx, "GET", u.String(), "", nil)
	if err != nil {
		return "", outputs, err
	}
	defer resp.Body.Close()
	name := remote
	if name == "" {
		name = u.Path
	}
	ext := strings.ToLower(filepath.Ext(name))
	if !validMesh("raw" + ext) {
		return "", outputs, fmt.Errorf("unsupported downloaded mesh type")
	}
	dest := filepath.Join(dir, "raw"+ext)
	file, err := os.OpenFile(dest, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0644)
	if err != nil {
		return "", outputs, err
	}
	complete := false
	defer func() {
		file.Close()
		if !complete {
			os.Remove(dest)
		}
	}()
	// Large raw files can remain local; --commit separately enforces GitHub's limit.
	n, err := io.Copy(file, resp.Body)
	if err != nil {
		return "", outputs, err
	}
	if n == 0 {
		return "", outputs, fmt.Errorf("generator downloaded an empty mesh")
	}
	if err = file.Close(); err != nil {
		return "", outputs, err
	}
	complete = true
	return dest, outputs, nil
}

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeTest(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
}
func isolated(t *testing.T) {
	t.Helper()
	old, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err = os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(old) })
}
func fakeGenerator(t *testing.T) *httptest.Server {
	t.Helper()
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/gradio_api/upload":
			if err := r.ParseMultipartForm(1 << 20); err != nil {
				t.Error(err)
			}
			f, _, err := r.FormFile("files")
			if err != nil {
				t.Error(err)
			} else {
				b, _ := io.ReadAll(f)
				f.Close()
				if string(b) != "reference" {
					t.Errorf("wrong upload %q", b)
				}
			}
			fmt.Fprint(w, `["/tmp/reference.png"]`)
		case "/gradio_api/info":
			fmt.Fprint(w, `{"named_endpoints":{"/shape_generation":{"parameters":[{"parameter_name":"image"},{"parameter_name":"steps"},{"parameter_name":"seed"}]}}}`)
		case "/gradio_api/call/shape_generation":
			var body struct {
				Data []any `json:"data"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
			}
			if len(body.Data) != 3 || body.Data[1] != float64(30) {
				t.Errorf("unexpected request %#v", body)
			}
			fmt.Fprint(w, `{"event_id":"test-job"}`)
		case "/gradio_api/call/shape_generation/test-job":
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintf(w, "event: heartbeat\ndata: null\n\nevent: complete\ndata: [{\"value\":{\"path\":\"/tmp/raw.glb\",\"url\":%q}}, {\"seed\":1234}]\n\n", server.URL+"/gradio_api/file=raw.glb")
		case "/gradio_api/file=raw.glb":
			fmt.Fprint(w, "mesh-data")
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	return server
}
func fakeBlender(t *testing.T) {
	t.Helper()
	old := executeBlender
	t.Cleanup(func() { executeBlender = old })
	executeBlender = func(ctx context.Context, binary string, args []string) error {
		values := map[string]string{}
		for i := 0; i+1 < len(args); i++ {
			values[args[i]] = args[i+1]
		}
		if values["--voxel-size"] != "0.12" || values["--height"] != "32" {
			t.Errorf("wrong Blender settings %v", values)
		}
		writeTest(t, values["--output"], "stl-data")
		writeTest(t, values["--report"], `{"status":"complete","watertight":true,"triangles_before":12,"triangles_after":48,"thin_walls":{"thin_spot_count":2}}`)
		return nil
	}
}
func TestRunSharedStages(t *testing.T) {
	isolated(t)
	writeTest(t, "projects/test/reference.png", "reference")
	writeTest(t, "scripts/optimize.py", "fixture")
	fakeBlender(t)
	c := defaults()
	c.Endpoint = fakeGenerator(t).URL
	c.Blender, _ = os.Executable()
	if err := pipeline(context.Background(), "run", "test", c, false); err != nil {
		t.Fatal(err)
	}
	files, err := filepath.Glob("projects/test/mesh/*/settings.json")
	if err != nil || len(files) != 1 {
		t.Fatalf("settings files %v %v", files, err)
	}
	var record map[string]any
	if err = readJSON(files[0], &record); err != nil {
		t.Fatal(err)
	}
	if record["status"] != "complete" {
		t.Fatal(record)
	}
	for _, field := range []string{"raw_mesh", "optimized_stl", "optimize_report"} {
		if _, err = os.Stat(record[field].(string)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = latestMesh("test", ""); err != nil {
		t.Fatal(err)
	}
	// Existing optimized output must not be overwritten.
	if _, _, _, err = optimizeMesh(context.Background(), c, record["raw_mesh"].(string)); err == nil {
		t.Fatal("overwrote output")
	}
}
func TestGradioStreamErrors(t *testing.T) {
	for _, stream := range []string{"event: error\ndata: \"out of VRAM\"\n\n", "event: heartbeat\ndata: null\n\n", "event: complete\ndata: invalid\n\n"} {
		if _, err := readEvents(strings.NewReader(stream)); err == nil {
			t.Fatal("accepted bad stream")
		}
	}
}
func TestOptions(t *testing.T) {
	isolated(t)
	writeTest(t, "custom.json", `{"height_mm":40,"endpoint":"http://localhost:1234"}`)
	c, arg, commit, err := options("run", []string{"tabaxi", "--config", "custom.json", "--height", "36", "--commit", "--print"})
	if err != nil || c.Height != 36 || arg != "tabaxi" || !commit || !c.DoPrint {
		t.Fatalf("%+v %s %v %v", c, arg, commit, err)
	}
	for _, args := range [][]string{{"tabaxi", "--height", "NaN"}, {"tabaxi", "--timeout", "0s"}, {"tabaxi", "--backend", "wifi"}} {
		if _, _, _, err = options("run", args); err == nil {
			t.Fatalf("accepted %v", args)
		}
	}
}
func TestMissingBlender(t *testing.T) {
	isolated(t)
	writeTest(t, "scripts/optimize.py", "fixture")
	c := defaults()
	c.Blender = "this-blender-does-not-exist"
	if _, _, err := blenderCommand(c); err == nil || !strings.Contains(err.Error(), "not installed") {
		t.Fatalf("%v", err)
	}
}
func TestGenerationFailureRecord(t *testing.T) {
	isolated(t)
	writeTest(t, "projects/test/reference.png", "reference")
	server := httptest.NewServer(http.NotFoundHandler())
	defer server.Close()
	c := defaults()
	c.Endpoint = server.URL
	if err := pipeline(context.Background(), "generate", "test", c, false); err == nil {
		t.Fatal("expected error")
	}
	paths, _ := filepath.Glob("projects/test/mesh/*/settings.json")
	var r map[string]any
	if len(paths) != 1 {
		t.Fatal(paths)
	}
	_ = readJSON(paths[0], &r)
	if r["status"] != "failed" {
		t.Fatal(r)
	}
}
func TestGradioTimeout(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Millisecond)
	defer cancel()
	<-ctx.Done()
	c := defaults()
	c.Endpoint = fakeGenerator(t).URL
	_, _, err := (gradio{c: c, client: &http.Client{}}).generate(ctx, "missing", t.TempDir())
	if err == nil {
		t.Fatal("expected error")
	}
}

func TestGradioRejectsUnknownSchema(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"named_endpoints":{"/shape_generation":{"parameters":[{"parameter_name":"image"},{"parameter_name":"new_required_field"}]}}}`)
	}))
	defer server.Close()
	c := defaults()
	c.Endpoint = server.URL
	if _, err := (gradio{c: c, client: &http.Client{}}).data(context.Background(), "uploaded"); err == nil || !strings.Contains(err.Error(), "new_required_field") {
		t.Fatalf("%v", err)
	}
}
func TestLegacyPrefixAndDataTemplate(t *testing.T) {
	c := defaults()
	c.APIPrefix = ""
	g := gradio{c: c}
	if g.api("upload") != "http://ruby:8080/upload" {
		t.Fatal(g.api("upload"))
	}
	g.c.Data = []any{"$reference", 1234}
	data, err := g.data(context.Background(), "uploaded.png")
	if err != nil {
		t.Fatal(err)
	}
	if data[0].(map[string]any)["path"] != "uploaded.png" {
		t.Fatal(data)
	}
}

func TestCommitOnlyRunOutputs(t *testing.T) {
	isolated(t)
	git := func(args ...string) string {
		t.Helper()
		out, err := exec.Command("git", args...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %s %v", args, out, err)
		}
		return string(out)
	}
	git("init", "-b", "main")
	git("config", "user.name", "Minis Test")
	git("config", "user.email", "minis@example.invalid")
	writeTest(t, "README.md", "test")
	writeTest(t, ".gitignore", "*.gcode\n")
	git("add", "README.md", ".gitignore")
	git("commit", "-m", "initial")
	writeTest(t, "unrelated.txt", "do not commit")
	writeTest(t, "projects/test/mesh/run/raw-optimized.stl", "stl")
	writeTest(t, "projects/test/mesh/run/settings.json", "{}")
	writeTest(t, "projects/test/mesh/run/print/result.json", "{}")
	writeTest(t, "projects/test/mesh/run/print/print.gcode", "G28\n")
	if err := commitResults(context.Background(), "test", "projects/test/mesh/run"); err != nil {
		t.Fatal(err)
	}
	names := git("show", "--pretty=format:", "--name-only", "HEAD")
	if strings.Contains(names, "unrelated") || strings.Contains(names, ".gcode") || !strings.Contains(names, "settings.json") {
		t.Fatal(names)
	}
	git("add", "unrelated.txt")
	if err := commitResults(context.Background(), "test", "projects/test/mesh/run"); err == nil {
		t.Fatal("accepted unrelated staging")
	}
}

// Thickening defaults must reach Blender, and a target below the threshold is a
// configuration error rather than a mesh that is remediated to a still-thin wall.
func TestThickenOptionsAndFlags(t *testing.T) {
	isolated(t)
	c, _, _, err := options("optimize", []string{"tabaxi"})
	if err != nil || c.ThickenTarget != 0.9 || c.ThickenThreshold != 0.8 || c.ThickenPasses != 4 || c.NoThicken {
		t.Fatalf("%+v %v", c, err)
	}
	for _, args := range [][]string{
		{"tabaxi", "--thicken-target", "0.5"},
		{"tabaxi", "--thicken-passes", "-1"},
		{"tabaxi", "--thicken-threshold", "0"},
	} {
		if _, _, _, err = options("optimize", args); err == nil {
			t.Fatalf("accepted %v", args)
		}
	}
	writeTest(t, "scripts/optimize.py", "fixture")
	writeTest(t, "mesh.stl", "solid")
	var captured []string
	executeBlender = func(ctx context.Context, binary string, args []string) error {
		captured = args
		return fmt.Errorf("stop after argument capture")
	}
	c = defaults()
	c.Blender = os.Args[0]
	c.NoThicken = true
	if _, _, _, err = optimizeMesh(context.Background(), c, "mesh.stl"); err == nil {
		t.Fatal("expected the stub failure")
	}
	joined := strings.Join(captured, " ")
	for _, want := range []string{"--thicken-target 0.9", "--thicken-threshold 0.8", "--thicken-passes 4", "--no-thicken"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing %q in %s", want, joined)
		}
	}
}

// Remediations must be echoed; silently altered geometry is the failure mode.
func TestRemediationSummary(t *testing.T) {
	var report OptimizeReport
	if lines := report.Summary(); len(lines) != 0 {
		t.Fatalf("%v", lines)
	}
	if err := json.Unmarshal([]byte(`{"remediations":[{"action":"thicken thin walls","pass":1,
		"thin_vertex_count":812,"measured_minimum_thickness_mm":0.2,"target_mm":0.9,
		"maximum_displacement_mm":0.35}]}`), &report); err != nil {
		t.Fatal(err)
	}
	lines := report.Summary()
	if len(lines) != 1 || !strings.Contains(lines[0], "812 vertices") ||
		!strings.Contains(lines[0], "thinnest 0.20 mm") || !strings.Contains(lines[0], "0.90 mm target") {
		t.Fatalf("%q", lines)
	}
}

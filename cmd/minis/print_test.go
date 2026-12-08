package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type fakeSerial struct {
	pending  strings.Builder
	commands []string
	status   string
	marlin   bool   // firmware without M408 support
	m105     string // M105 acknowledgment line (Marlin puts temperatures on "ok")
	sd       string // M27 response override
	silent   bool   // firmware that answers nothing at all
}

func (f *fakeSerial) Write(b []byte) (int, error) {
	s := strings.TrimSpace(string(b))
	f.commands = append(f.commands, s)
	if f.silent {
		return len(b), nil
	}
	switch s {
	case "M115":
		f.pending.WriteString("FIRMWARE_NAME:Marlin\nok\n")
	case "M408 S0":
		if f.marlin {
			f.pending.WriteString("echo:Unknown command: \"M408 S0\"\nok\n")
		} else {
			fmt.Fprintf(&f.pending, "{\"status\":%q}\nok\n", f.status)
		}
	case "M27":
		if f.sd != "" {
			fmt.Fprintf(&f.pending, "%s\nok\n", f.sd)
		} else {
			f.pending.WriteString("Not SD printing\nok\n")
		}
	case "M105":
		if f.m105 != "" {
			fmt.Fprintf(&f.pending, "%s\n", f.m105)
		} else {
			f.pending.WriteString("ok\n")
		}
	default:
		f.pending.WriteString("ok\n")
	}
	return len(b), nil
}
func (f *fakeSerial) Read(b []byte) (int, error) {
	s := f.pending.String()
	if s == "" {
		return 0, io.EOF
	}
	n := copy(b, s)
	f.pending.Reset()
	f.pending.WriteString(s[n:])
	return n, nil
}
func (f *fakeSerial) Close() error                       { return nil }
func (f *fakeSerial) SetReadTimeout(time.Duration) error { return nil }
func TestSerialHandshakeAndDrain(t *testing.T) {
	f := &fakeSerial{status: "I"}
	s := &serialPrinter{port: f, cfg: defaults().Print}
	path := filepath.Join(t.TempDir(), "print.gcode")
	writeTest(t, path, "; comment\nG28\nG1 X1 ; move\n")
	if err := s.Print(context.Background(), path, func(float64, string) {}); err != nil {
		t.Fatal(err)
	}
	all := strings.Join(f.commands, "|")
	for _, want := range []string{"M408 S0", "M27", numbered(1, "G28"), numbered(2, "G1 X1"), "M400|M104 S0|M140 S0|M107"} {
		if !strings.Contains(all, want) {
			t.Fatalf("missing %q in %s", want, all)
		}
	}
	f.status = "P"
	if err := s.Ready(context.Background()); err == nil {
		t.Fatal("accepted busy printer")
	}
	f.status = ""
	if err := s.Ready(context.Background()); err == nil {
		t.Fatal("accepted unknown printer state")
	}
	s.active = true
	if err := s.Cancel(context.Background()); err != nil {
		t.Fatal(err)
	}
	if f.commands[len(f.commands)-1] != "M112" {
		t.Fatal("no stop")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	count := len(f.commands)
	if _, err := s.command(ctx, "G28"); err == nil || len(f.commands) != count {
		t.Fatal("wrote after cancellation")
	}
}
func TestOctoReadyRejectsBusy(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"state":{"text":"Printing","flags":{"operational":true,"ready":true,"printing":true}}}`)
	}))
	defer server.Close()
	c := defaults().Print
	c.OctoEndpoint = server.URL
	if err := newOcto(c).Ready(context.Background()); err == nil {
		t.Fatal("accepted busy printer")
	}
}
func TestOctoPrintAndHistory(t *testing.T) {
	started := false
	polls := 0
	uploaded := false
	selected := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/printer":
			fmt.Fprint(w, `{"state":{"text":"Operational","flags":{"operational":true,"ready":true}}}`)
		case "/api/files/local":
			if err := r.ParseMultipartForm(1 << 20); err != nil {
				t.Error(err)
			}
			if r.FormValue("print") != "false" {
				t.Error("upload started print")
			}
			uploaded = true
			fmt.Fprint(w, `{"files":{"local":{"path":"minis-test.gcode"}}}`)
		case "/api/files/local/minis-test.gcode":
			if r.Method == "POST" {
				selected = true
				w.WriteHeader(204)
			} else {
				fmt.Fprintf(w, `{"prints":{"last":{"success":true,"date":%d}}}`, time.Now().Unix())
			}
		case "/api/job":
			if r.Method == "POST" {
				if !uploaded || !selected {
					t.Error("started before upload/select")
				}
				started = true
				w.WriteHeader(204)
				return
			}
			state := "Operational"
			if started {
				polls++
				if polls == 1 {
					state = "Printing"
				}
			}
			fmt.Fprintf(w, `{"state":%q,"job":{"file":{"path":"minis-test.gcode","origin":"local"}},"progress":{"completion":100}}`, state)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	c := defaults().Print
	c.OctoEndpoint = server.URL
	c.Poll = "1ms"
	o := newOcto(c)
	p := filepath.Join(t.TempDir(), "test.gcode")
	writeTest(t, p, "G28\n")
	if err := o.Print(context.Background(), p, func(float64, string) {}); err != nil {
		t.Fatal(err)
	}
	if !started || o.active {
		t.Fatal("did not complete")
	}
}
func TestSliceInvocation(t *testing.T) {
	isolated(t)
	writeTest(t, "profiles/test.json", `{"machine_definition":"machine","extruder_definition":"extruder","settings":{"layer_height":"0.12"}}`)
	writeTest(t, "cura/definitions/machine.def.json", "{}")
	writeTest(t, "cura/extruders/extruder.def.json", "{}")
	old := executeCura
	defer func() { executeCura = old }()
	executeCura = func(ctx context.Context, binary string, args, env []string) error {
		joined := strings.Join(args, "|")
		for _, want := range []string{"slice|-j|" + filepath.Join("cura", "definitions", "machine.def.json"), "-e0|-j|" + filepath.Join("cura", "extruders", "extruder.def.json"), "layer_height=0.12", "-l|model.stl"} {
			if !strings.Contains(joined, want) {
				t.Error(joined)
			}
		}
		writeTest(t, "out.gcode", "G28\n")
		return nil
	}
	c := defaults()
	c.Print.CuraEngine, _ = os.Executable()
	c.Print.Profile = "profiles/test.json"
	c.Print.CuraDefinitions = "cura"
	if err := sliceMesh(context.Background(), c, "model.stl", "out.gcode"); err != nil {
		t.Fatal(err)
	}
}
func TestNoImplicitPrint(t *testing.T) {
	c, arg, _, err := options("run", []string{"tabaxi"})
	if err != nil || arg != "tabaxi" || c.DoPrint {
		t.Fatalf("implicit printing: %+v %v", c, err)
	}
}

func TestOctoCancelOnlyOwnedJob(t *testing.T) {
	cancelled := false
	jobPath := "other.gcode"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" {
			cancelled = true
			w.WriteHeader(204)
			return
		}
		fmt.Fprintf(w, `{"state":"Printing","job":{"file":{"path":%q,"origin":"local"}}}`, jobPath)
	}))
	defer server.Close()
	c := defaults().Print
	c.OctoEndpoint = server.URL
	o := newOcto(c)
	o.active = true
	o.jobPath = "ours.gcode"
	if err := o.Cancel(context.Background()); err == nil || cancelled {
		t.Fatal("cancelled unrelated job")
	}
	jobPath = "ours.gcode"
	if err := o.Cancel(context.Background()); err != nil || !cancelled {
		t.Fatalf("cancel: %v", err)
	}
}
func TestAutoDoesNotFallBackOnAuthFailure(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(401) }))
	defer server.Close()
	c := defaults()
	c.Print.OctoEndpoint = server.URL
	c.Print.Port = "INVALID-PORT"
	if _, err := printerBackend(context.Background(), c); err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("wrong fallback: %v", err)
	}
}
func TestPrintBusyOutcomeAndNoSlicing(t *testing.T) {
	isolated(t)
	writeTest(t, "projects/test/mesh/raw-optimized.stl", "stl")
	writeTest(t, "projects/test/mesh/raw-optimized.json", `{"status":"complete","watertight":true}`)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"state":{"text":"Printing","flags":{"operational":true,"ready":true,"printing":true}}}`)
	}))
	defer server.Close()
	c := defaults()
	c.Print.Backend = "octoprint"
	c.Print.OctoEndpoint = server.URL
	old := executeCura
	defer func() { executeCura = old }()
	executeCura = func(context.Context, string, []string, []string) error { t.Fatal("sliced while busy"); return nil }
	if err := printProject(context.Background(), "test", c); err == nil {
		t.Fatal("accepted busy printer")
	}
	paths, _ := filepath.Glob("projects/test/mesh/print-*/print-result.json")
	if len(paths) != 1 {
		t.Fatal(paths)
	}
	var record map[string]any
	if err := readJSON(paths[0], &record); err != nil {
		t.Fatal(err)
	}
	if record["success"] != false || record["status"] != "failed" {
		t.Fatal(record)
	}
	if _, err := os.Stat("projects/test/.print-lock"); !os.IsNotExist(err) {
		t.Fatal("lock not released")
	}
}

func TestSerialMarlinReadiness(t *testing.T) {
	ctx := context.Background()
	ready := func(f *fakeSerial) error {
		return (&serialPrinter{port: f, cfg: defaults().Print}).Ready(ctx)
	}
	// Stock Marlin, idle: no M408, SD idle, every heater target zero.
	idle := &fakeSerial{marlin: true, m105: "ok T:24.69 /0.00 B:24.04 /0.00 @:0 B@:0"}
	if err := ready(idle); err != nil {
		t.Fatalf("rejected idle Marlin printer: %v", err)
	}
	for _, want := range []string{"M115", "M408 S0", "M27", "M105"} {
		if !strings.Contains(strings.Join(idle.commands, "|"), want) {
			t.Fatalf("missing %q in %v", want, idle.commands)
		}
	}
	// Mid-print: hotend target active.
	if err := ready(&fakeSerial{marlin: true, m105: "ok T:205.0 /205.0 B:60.0 /60.0"}); err == nil {
		t.Fatal("accepted a Marlin printer that is printing")
	}
	// Bed preheating alone is still not idle.
	if err := ready(&fakeSerial{marlin: true, m105: "ok T:24.0 /0.00 B:41.2 /60.0"}); err == nil {
		t.Fatal("accepted a Marlin printer with the bed heating")
	}
	// No parsable temperature report: no proof of idle, so fail closed.
	if err := ready(&fakeSerial{marlin: true}); err == nil {
		t.Fatal("accepted a Marlin printer that reported no temperatures")
	}
	// SD job running: rejected regardless of heaters.
	if err := ready(&fakeSerial{marlin: true, m105: "ok T:24 /0 B:24 /0", sd: "SD printing byte 1234/5678"}); err == nil {
		t.Fatal("accepted a printer busy with an SD job")
	}
	// Firmware that answers nothing at all.
	if err := ready(&fakeSerial{silent: true}); err == nil {
		t.Fatal("accepted an unresponsive printer")
	}
	// An explicit non-idle M408 status must fail outright, never fall back to Marlin.
	busy := &fakeSerial{status: "P", m105: "ok T:24 /0 B:24 /0"}
	if err := ready(busy); err == nil {
		t.Fatal("accepted a busy M408 printer")
	}
	if strings.Contains(strings.Join(busy.commands, "|"), "M105") {
		t.Fatal("fell back to the Marlin path after an explicit busy status")
	}
}

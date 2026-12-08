package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

type Progress func(float64, string)
type Printer interface {
	Ready(context.Context) error
	Print(context.Context, string, Progress) error
	Cancel(context.Context) error
	Close() error
	Name() string
}

func printerBackend(ctx context.Context, c Config) (Printer, error) {
	if c.Print.Backend != "serial" {
		o := newOcto(c.Print)
		if c.Print.Backend == "octoprint" {
			return o, nil
		}
		probe, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		resp, err := o.request(probe, "GET", "/api/version", "", nil)
		if err == nil {
			resp.Body.Close()
			return o, nil
		}
		// Only an unreachable server permits fallback; auth/protocol errors fail closed.
		var network net.Error
		if !errors.As(err, &network) {
			return nil, fmt.Errorf("OctoPrint detected but unavailable: %w", err)
		}
	}
	if c.Print.Port == "" {
		return nil, fmt.Errorf("OctoPrint not reachable; direct serial requires --port (e.g. COM3) on the PC physically connected to the printer")
	}
	return newSerialPrinter(c.Print)
}
func latestMesh(project string, explicit string) (string, error) {
	if !projectName.MatchString(project) {
		return "", fmt.Errorf("invalid project name")
	}
	root, err := filepath.Abs(filepath.Join("projects", project))
	if err != nil {
		return "", err
	}
	if info, err := os.Lstat(root); err != nil || !info.IsDir() {
		return "", fmt.Errorf("project directory not found")
	}
	var paths []string
	if explicit != "" {
		p, err := filepath.Abs(explicit)
		if err != nil {
			return "", err
		}
		rel, err := filepath.Rel(root, p)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
			return "", fmt.Errorf("--mesh must be inside the project")
		}
		paths = append(paths, p)
	} else {
		err = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if !d.IsDir() && strings.HasSuffix(path, "-optimized.stl") {
				paths = append(paths, path)
			}
			return nil
		})
		if err != nil {
			return "", err
		}
		sort.Slice(paths, func(i, j int) bool {
			a, _ := os.Stat(paths[i])
			b, _ := os.Stat(paths[j])
			if a == nil || b == nil {
				return paths[i] > paths[j]
			}
			return a.ModTime().After(b.ModTime())
		})
	}
	if len(paths) == 0 {
		return "", fmt.Errorf("no optimized STL in project; run minis run %s first", project)
	}
	stl := paths[0]
	if !strings.HasSuffix(stl, "-optimized.stl") {
		return "", fmt.Errorf("mesh must be an -optimized.stl with its verification report")
	}
	reportPath := strings.TrimSuffix(stl, ".stl") + ".json"
	var report OptimizeReport
	if err = readJSON(reportPath, &report); err != nil {
		return "", err
	}
	if report.Status != "complete" || !report.Watertight {
		return "", fmt.Errorf("mesh report does not confirm complete watertight optimization")
	}
	return stl, nil
}
func printProject(ctx context.Context, project string, c Config) error {
	stl, err := latestMesh(project, c.Mesh)
	if err != nil {
		return err
	}
	return printMesh(ctx, project, c, stl)
}
func printMesh(ctx context.Context, project string, c Config, stl string) (err error) {
	if !projectName.MatchString(project) {
		return fmt.Errorf("invalid project name")
	}
	// Cross-process project lock also lets minis cancel signal the active host.
	lock := filepath.Join("projects", project, ".print-lock")
	if err = os.Mkdir(lock, 0700); err != nil {
		return fmt.Errorf("project already has a print controller, or cannot acquire lock: %w", err)
	}
	defer os.RemoveAll(lock)
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		ticker := time.NewTicker(250 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-cctx.Done():
				return
			case <-ticker.C:
				if _, err := os.Stat(filepath.Join(lock, "cancel")); err == nil {
					cancel()
					return
				}
			}
		}
	}()
	dir, err := os.MkdirTemp(filepath.Dir(stl), "print-"+time.Now().UTC().Format("20060102T150405Z")+"-")
	if err != nil {
		return err
	}
	start := time.Now()
	record := map[string]any{"project": project, "optimized_stl": stl, "started_at": start.UTC(), "status": "preparing", "success": false, "profile": c.Print.Profile, "print_config": c.Print}
	reportPath := filepath.Join(dir, "print-result.json")
	if err = jsonFile(reportPath, record); err != nil {
		return err
	}
	defer func() {
		record["finished_at"] = time.Now().UTC()
		record["duration_seconds"] = time.Since(start).Seconds()
		record["success"] = err == nil
		if err != nil {
			record["status"] = "failed"
			record["error"] = err.Error()
			if cctx.Err() != nil {
				record["status"] = "cancelled"
			}
		} else {
			record["status"] = "complete"
		}
		if writeErr := jsonFile(reportPath, record); writeErr != nil {
			err = fmt.Errorf("save print result: %w (print error: %v)", writeErr, err)
		}
		fmt.Println("Print outcome:", record["status"], "Report:", reportPath)
	}()
	backend, err := printerBackend(cctx, c)
	if err != nil {
		return err
	}
	defer backend.Close()
	record["backend"] = backend.Name()
	if err = backend.Ready(cctx); err != nil {
		return fmt.Errorf("printer not ready: %w", err)
	}
	var sliceProfile SliceProfile
	if err = readJSON(c.Print.Profile, &sliceProfile); err != nil {
		return fmt.Errorf("read slice profile: %w", err)
	}
	record["slice_profile"] = sliceProfile
	gcode := filepath.Join(dir, "print.gcode")
	fmt.Println("Slicing", stl, "with", c.Print.Profile)
	if err = sliceMesh(cctx, c, stl, gcode); err != nil {
		return err
	}
	record["gcode"] = gcode
	// Recheck after potentially lengthy slicing, immediately before starting.
	if err = backend.Ready(cctx); err != nil {
		return fmt.Errorf("printer no longer ready: %w", err)
	}
	fmt.Printf("STARTING PHYSICAL PRINT: project %s via %s\n", project, backend.Name())
	record["status"] = "printing"
	if err = jsonFile(reportPath, record); err != nil {
		return err
	}
	printStart := time.Now()
	record["print_started_at"] = printStart.UTC()
	err = backend.Print(cctx, gcode, func(percent float64, message string) { fmt.Printf("Print %.1f%%: %s\n", percent, message) })
	record["print_duration_seconds"] = time.Since(printStart).Seconds()
	if err != nil {
		cleanup, stop := context.WithTimeout(context.Background(), 15*time.Second)
		defer stop()
		if cancelErr := backend.Cancel(cleanup); cancelErr != nil {
			record["cancel_error"] = cancelErr.Error()
		}
	}
	return err
}
func cancelProject(ctx context.Context, project string, c Config) error {
	if !projectName.MatchString(project) {
		return fmt.Errorf("invalid project name")
	}
	lock := filepath.Join("projects", project, ".print-lock")
	if info, err := os.Stat(lock); err != nil || !info.IsDir() {
		return fmt.Errorf("no local print controller for project; cancel from the active host/OctoPrint UI")
	}
	if err := os.WriteFile(filepath.Join(lock, "cancel"), []byte("cancel\n"), 0600); err != nil {
		return err
	}
	fmt.Println("Cancellation requested; controller will record the outcome. Direct serial cancellation uses M112 and requires printer reset.")
	return nil
}

var printerHTTPClient = &http.Client{Timeout: 15 * time.Second}

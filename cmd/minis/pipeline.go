package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"syscall"
	"time"
)

var projectName = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)

func projectReference(name string) (string, string, error) {
	if !projectName.MatchString(name) {
		return "", "", fmt.Errorf("invalid project name")
	}
	root := filepath.Join("projects", name)
	info, err := os.Lstat(root)
	if err != nil || !info.IsDir() {
		return "", "", fmt.Errorf("project must be an existing directory (not a symlink): %s", root)
	}
	candidates := []string{}
	for _, ext := range []string{"png", "jpg", "jpeg", "webp"} {
		p := filepath.Join(root, "reference."+ext)
		if info, err := os.Stat(p); err == nil && !info.IsDir() {
			candidates = append(candidates, p)
		}
	}
	entries, _ := os.ReadDir(filepath.Join(root, "reference"))
	for _, entry := range entries {
		switch filepath.Ext(entry.Name()) {
		case ".png", ".jpg", ".jpeg", ".webp":
			if !entry.IsDir() {
				candidates = append(candidates, filepath.Join(root, "reference", entry.Name()))
			}
		}
	}
	if len(candidates) != 1 {
		return "", "", fmt.Errorf("project needs exactly one confirmed reference image; found %d (use reference.png or reference/)", len(candidates))
	}
	return root, candidates[0], nil
}
func readJSON(path string, v any) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}
func jsonFile(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(b, '\n'), 0644)
}
func pipeline(ctx context.Context, stage, project string, c Config, commit bool) error {
	root, reference, err := projectReference(project)
	if err != nil {
		return err
	}
	if stage == "run" {
		if _, _, err = blenderCommand(c); err != nil {
			return err
		}
	}
	if commit {
		cmd := exec.CommandContext(ctx, "git", "diff", "--cached", "--quiet")
		if err = cmd.Run(); err != nil {
			return fmt.Errorf("--commit requires an empty staging area")
		}
	}
	meshDir := filepath.Join(root, "mesh")
	if err = os.MkdirAll(meshDir, 0755); err != nil {
		return err
	}
	dir, err := os.MkdirTemp(meshDir, time.Now().UTC().Format("20060102T150405Z")+"-")
	if err != nil {
		return err
	}
	settingsPath := filepath.Join(dir, "settings.json")
	record := map[string]any{"project": project, "reference": reference, "started_at": time.Now().UTC(), "config": c, "status": "started"}
	if err = jsonFile(settingsPath, record); err != nil {
		return err
	}
	// Preserve partial results and a useful failure record for debugging.
	err = func() error {
		fmt.Println("Generating shape on", c.Endpoint)
		raw, outputs, err := (gradio{c: c, client: &http.Client{}}).generate(ctx, reference, dir)
		if err != nil {
			return err
		}
		record["raw_mesh"] = raw
		record["generator_outputs"] = outputs
		if stage == "run" {
			fmt.Println("Optimizing", raw)
			stl, reportPath, report, err := optimizeMesh(ctx, c, raw)
			if err != nil {
				return err
			}
			record["optimized_stl"] = stl
			record["optimize_report"] = reportPath
			if c.DoPrint {
				if err := printMesh(ctx, project, c, stl); err != nil {
					return err
				}
			}
			fmt.Printf("Watertight: %t; triangles: %d -> %d; thin samples under 0.8 mm: %d\n", report.Watertight, report.Before, report.After, report.Thin.Count)
			for _, line := range report.Summary() {
				fmt.Println(line)
			}
		}
		return nil
	}()
	record["finished_at"] = time.Now().UTC()
	record["status"] = "complete"
	if err != nil {
		record["status"] = "failed"
		record["error"] = err.Error()
	}
	if writeErr := jsonFile(settingsPath, record); writeErr != nil {
		return fmt.Errorf("save run settings: %w (stage error: %v)", writeErr, err)
	}
	if err != nil {
		return fmt.Errorf("%s failed; partial results/settings at %s: %w", stage, dir, err)
	}
	fmt.Println("Results:", dir, "Settings:", settingsPath)
	if commit {
		return commitResults(ctx, project, dir)
	}
	return nil
}
func commitResults(ctx context.Context, project, dir string) error {
	var files []string
	if err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("cannot commit nonregular output: %s", path)
		}
		if filepath.Ext(path) == ".gcode" {
			return nil
		}
		if info.Size() > 100_000_000 {
			return fmt.Errorf("output exceeds repository's 100 MB policy; results retained locally, nothing staged: %s", path)
		}

		files = append(files, path)
		return nil
	}); err != nil {
		return err
	}
	// Recheck after the long-running pipeline before adding only its own files.
	if err := exec.CommandContext(ctx, "git", "diff", "--cached", "--quiet").Run(); err != nil {
		return fmt.Errorf("staging area changed during generation; results retained, nothing added")
	}
	args := append([]string{"add", "--"}, files...)
	if output, err := exec.CommandContext(ctx, "git", args...).CombinedOutput(); err != nil {
		return fmt.Errorf("git add: %s: %w", output, err)
	}
	args = append([]string{"commit", "-m", "Add generated miniature results for " + project, "--"}, files...)
	output, err := exec.CommandContext(ctx, "git", args...).CombinedOutput()
	fmt.Print(string(output))
	if err != nil {
		return fmt.Errorf("git commit failed; outputs may remain staged: %w", err)
	}
	return nil
}
func stageCommand(stage string, args []string) error {
	c, arg, commit, err := options(stage, args)
	if err != nil {
		return err
	}
	timeout, _ := time.ParseDuration(c.Timeout)
	signalCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(signalCtx, timeout)
	defer cancel()
	if stage == "print" {
		return printProject(ctx, arg, c)
	}
	if stage == "cancel" {
		return cancelProject(ctx, arg, c)
	}
	if stage == "optimize" {
		stl, reportPath, report, err := optimizeMesh(ctx, c, arg)
		if err != nil {
			return err
		}
		fmt.Printf("Optimized: %s\nReport: %s\nWatertight: %t; triangles %d -> %d; thin samples: %d\n", stl, reportPath, report.Watertight, report.Before, report.After, report.Thin.Count)
		for _, line := range report.Summary() {
			fmt.Println(line)
		}
		return nil
	}
	return pipeline(ctx, stage, arg, c, commit)
}

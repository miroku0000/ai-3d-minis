package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

type OptimizeReport struct {
	Status     string `json:"status"`
	Watertight bool   `json:"watertight"`
	Before     int    `json:"triangles_before"`
	After      int    `json:"triangles_after"`
	Thin       struct {
		Count int `json:"thin_spot_count"`
	} `json:"thin_walls"`
}

func blenderCommand(c Config) (string, string, error) {
	script, err := filepath.Abs(c.Script)
	if err != nil {
		return "", "", err
	}
	if _, err = os.Stat(script); err != nil {
		return "", "", fmt.Errorf("bundled script missing; run from repo root or set --script: %w", err)
	}
	binary, err := exec.LookPath(c.Blender)
	if err != nil {
		return "", "", fmt.Errorf("Blender is not installed or not on PATH; install Blender 4.2+ or set --blender: %w", err)
	}
	return binary, script, nil
}

var executeBlender = func(ctx context.Context, binary string, args []string) error {
	cmd := exec.CommandContext(ctx, binary, args...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

func optimizeMesh(ctx context.Context, c Config, input string) (string, string, OptimizeReport, error) {
	var report OptimizeReport
	input, err := filepath.Abs(input)
	if err != nil {
		return "", "", report, err
	}
	ext := strings.ToLower(filepath.Ext(input))
	if ext != ".glb" && ext != ".obj" && ext != ".stl" {
		return "", "", report, fmt.Errorf("input must be GLB, OBJ or STL")
	}
	if info, err := os.Stat(input); err != nil || info.IsDir() {
		return "", "", report, fmt.Errorf("input must be an existing mesh file: %s", input)
	}
	binary, script, err := blenderCommand(c)
	if err != nil {
		return "", "", report, err
	}
	stem := strings.TrimSuffix(input, filepath.Ext(input)) + "-optimized"
	output, reportPath := stem+".stl", stem+".json"
	for _, p := range []string{output, reportPath} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			return "", "", report, fmt.Errorf("refusing to overwrite %s", p)
		}
	}
	number := func(v float64) string { return strconv.FormatFloat(v, 'g', -1, 64) }
	args := []string{"--background", "--factory-startup", "--python-exit-code", "1", "--python", script, "--", "--input", input, "--output", output, "--report", reportPath, "--voxel-size", number(c.Voxel), "--height", number(c.Height), "--base-diameter", number(c.Base)}
	if c.NoBase {
		args = append(args, "--no-base")
	}
	if err := executeBlender(ctx, binary, args); err != nil {
		return "", "", report, fmt.Errorf("Blender optimization failed; inspect %s if present: %w", reportPath, err)
	}
	b, err := os.ReadFile(reportPath)
	if err != nil {
		return "", "", report, err
	}
	if err = json.Unmarshal(b, &report); err != nil {
		return "", "", report, err
	}
	if report.Status != "complete" || !report.Watertight {
		return "", "", report, fmt.Errorf("Blender did not report a complete watertight mesh: %s", reportPath)
	}
	if info, err := os.Stat(output); err != nil || info.Size() == 0 {
		return "", "", report, fmt.Errorf("Blender did not create a nonempty STL")
	}
	return output, reportPath, report, nil
}

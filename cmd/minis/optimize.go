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

// Remediation is one automatic printability fix the optimize stage applied.
type Remediation struct {
	Action     string  `json:"action"`
	Pass       int     `json:"pass"`
	Vertices   int     `json:"thin_vertex_count"`
	Minimum    float64 `json:"measured_minimum_thickness_mm"`
	Target     float64 `json:"target_mm"`
	Maximum    float64 `json:"maximum_displacement_mm"`
	Degenerate int     `json:"degenerate_sample_count"`
	Shells     int     `json:"shells_removed"`
	Faces      int     `json:"faces_removed"`
}

type OptimizeReport struct {
	Status     string `json:"status"`
	Watertight bool   `json:"watertight"`
	Before     int    `json:"triangles_before"`
	After      int    `json:"triangles_after"`
	Thin       struct {
		Count int `json:"thin_spot_count"`
	} `json:"thin_walls"`
	Remediations []Remediation `json:"remediations"`
}

// Summary lists each automatic printability fix the optimize stage applied, so
// remediation is reported rather than silently baked into the STL.
func (r OptimizeReport) Summary() []string {
	lines := make([]string, 0, len(r.Remediations))
	for _, m := range r.Remediations {
		if m.Shells > 0 {
			lines = append(lines, fmt.Sprintf("Remediated (pass %d): %s; dropped %d shell(s), %d faces",
				m.Pass, m.Action, m.Shells, m.Faces))
			continue
		}
		line := fmt.Sprintf("Remediated (pass %d): %s; %d vertices, thinnest %.2f mm -> %.2f mm target, moved up to %.3f mm",
			m.Pass, m.Action, m.Vertices, m.Minimum, m.Target, m.Maximum)
		if m.Degenerate > 0 {
			line += fmt.Sprintf("; %d coincident-facet samples left to the remesh", m.Degenerate)
		}
		lines = append(lines, line)
	}
	return lines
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
	args := []string{"--background", "--factory-startup", "--python-exit-code", "1", "--python", script, "--", "--input", input, "--output", output, "--report", reportPath, "--voxel-size", number(c.Voxel), "--height", number(c.Height), "--base-diameter", number(c.Base),
		"--thicken-target", number(c.ThickenTarget), "--thicken-threshold", number(c.ThickenThreshold),
		"--thicken-passes", strconv.Itoa(c.ThickenPasses)}
	if c.NoBase {
		args = append(args, "--no-base")
	}
	if c.NoThicken {
		args = append(args, "--no-thicken")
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

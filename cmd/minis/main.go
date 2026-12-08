// Command minis keeps track of the local reference-to-print workflow.
package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
)

const usage = "usage: minis new <name> | run <project> [flags] | generate <project> [flags] | optimize <mesh> [flags] | print <project> [flags] | cancel <project> [flags]"

func main() {
	if err := run(os.Args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return
		}
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("%s", usage)
	}
	switch args[0] {
	case "help", "-h", "--help":
		fmt.Println(usage)
		return nil
	case "run", "generate", "optimize", "print", "cancel":
		return stageCommand(args[0], args[1:])
	case "new":
		if len(args) != 2 {
			return fmt.Errorf("usage: minis new <name>")
		}
		return newProject(args[1])
	default:
		return fmt.Errorf("unknown subcommand %q; %s", args[0], usage)
	}
}

func newProject(name string) error {
	if !regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`).MatchString(name) {
		return fmt.Errorf("invalid project name: use lowercase letters, digits, and internal hyphens")
	}
	if _, err := os.Stat("go.mod"); err != nil {
		return fmt.Errorf("run minis new from the repository root: %w", err)
	}
	root := filepath.Join("projects", name)
	if err := os.Mkdir(root, 0755); err != nil {
		return fmt.Errorf("create project (existing projects are not overwritten): %w", err)
	}
	// Remove only this newly created directory if scaffolding fails.
	complete := false
	defer func() {
		if !complete {
			_ = os.RemoveAll(root)
		}
	}()
	for _, dir := range []string{"reference", "mesh"} {
		if err := os.Mkdir(filepath.Join(root, dir), 0755); err != nil {
			return err
		}
	}
	files := map[string]string{
		"README.md":           "# " + name + "\n\n## Character notes\n\nTODO: describe the character.\n\n## Status\n\n- Reference: pending.\n- Mesh generation on ruby: pending.\n- Optimization: pending.\n- Print: pending.\n\nUse `minis run " + name + "` to generate and optimize; append --print only to intentionally start printing.\n",
		"reference/README.md": "# Reference images\n\nPlace confirmed character reference images here.\n",
		"mesh/README.md":      "# Printable mesh\n\nKeep the final STL/GLB and its <name>-optimized.stl / <name>-optimized.json here, not every intermediate. Files over 100 MB must stay outside the repository.\n",
		"settings.md":         "# Settings\n\n- Generator: Hunyuan3D 2.1, shape-only, on ruby.\n- Runtime: Hunyuan3D-2-WinPortable, mmgp low-VRAM offloading.\n- Textures: skipped (single-color print).\n- Seed / generation parameters: pending.\n- Exported mesh: pending.\n- Optimize: voxel 0.12 mm; height 32 mm; base diameter 25 mm (defaults).\n- Per-run settings and reports: mesh/<run>/.\n- Scale / base overrides: pending.\n",
		"print-results.md":    "# Print results\n\nStatus: pending.\n\n- Slicer: CuraEngine (automated); OrcaSlicer for review.\n- Printer: Creality Ender-3 V3 SE.\n- Material, layer height, supports, orientation: pending.\n- Result, photos, and lessons: pending.\n",
	}
	for path, content := range files {
		if err := os.WriteFile(filepath.Join(root, path), []byte(content), 0644); err != nil {
			return err
		}
	}
	complete = true
	fmt.Println("Created", root)
	return nil
}

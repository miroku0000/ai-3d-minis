package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"math"
	"os"
	"time"
)

type PrintConfig struct {
	Backend         string `json:"backend"`
	CuraEngine      string `json:"cura_engine"`
	CuraDefinitions string `json:"cura_definitions"`
	Profile         string `json:"profile"`
	OctoEndpoint    string `json:"octoprint_endpoint"`
	KeyEnv          string `json:"octoprint_key_env"`
	Port            string `json:"serial_port"`
	Baud            int    `json:"serial_baud"`
	Poll            string `json:"poll_interval"`
	AckTimeout      string `json:"ack_timeout"`
}

type Config struct {
	Print   PrintConfig `json:"printing"`
	DoPrint bool        `json:"-"`
	Mesh    string      `json:"-"`

	Endpoint         string         `json:"endpoint"`
	APIPrefix        string         `json:"api_prefix"`
	APIName          string         `json:"api_name"`
	Blender          string         `json:"blender"`
	Script           string         `json:"script"`
	Voxel            float64        `json:"voxel_size_mm"`
	Height           float64        `json:"height_mm"`
	Base             float64        `json:"base_diameter_mm"`
	NoBase           bool           `json:"no_base"`
	ThickenTarget    float64        `json:"thicken_target_mm"`
	ThickenThreshold float64        `json:"thicken_threshold_mm"`
	ThickenPasses    int            `json:"thicken_passes"`
	NoThicken        bool           `json:"no_thicken"`
	Timeout          string         `json:"timeout"`
	Parameters       map[string]any `json:"generator_parameters"`
	// Optional positional data for a portable pack whose schema differs from upstream.
	Data []any `json:"gradio_data,omitempty"`
}

func defaults() Config {
	return Config{Print: PrintConfig{Backend: "auto", CuraEngine: "CuraEngine", Profile: "profiles/ender3-v3-se-pla.json", OctoEndpoint: "http://ruby:5000", KeyEnv: "OCTOPRINT_API_KEY", Baud: 115200, Poll: "2s", AckTimeout: "10m"}, Endpoint: "http://ruby:8080", APIPrefix: "/gradio_api", APIName: "shape_generation", Blender: "blender", Script: "scripts/optimize.py", Voxel: 0.12, Height: 32, Base: 25, ThickenTarget: 0.9, ThickenThreshold: 0.8, ThickenPasses: 4, Timeout: "24h", Parameters: map[string]any{"steps": 30, "guidance_scale": 5.0, "seed": 1234, "octree_resolution": 256, "check_box_rembg": true, "num_chunks": 8000, "randomize_seed": false}}
}

func options(stage string, args []string) (Config, string, bool, error) {
	c := defaults()
	configPath := "minis.json"
	// Read config before binding flags, regardless of its position.
	for i, a := range args {
		if a == "--config" && i+1 < len(args) {
			configPath = args[i+1]
		}
		if len(a) > 9 && a[:9] == "--config=" {
			configPath = a[9:]
		}
	}
	if b, err := os.ReadFile(configPath); err == nil {
		if err = json.Unmarshal(b, &c); err != nil {
			return c, "", false, fmt.Errorf("config: %w", err)
		}
	} else if !os.IsNotExist(err) || configPath != "minis.json" {
		return c, "", false, err
	}
	f := flag.NewFlagSet(stage, flag.ContinueOnError)
	f.StringVar(&configPath, "config", configPath, "JSON config file")
	f.StringVar(&c.Endpoint, "endpoint", c.Endpoint, "local generator URL")
	f.StringVar(&c.APIPrefix, "api-prefix", c.APIPrefix, "Gradio API prefix (empty for older Gradio)")
	f.StringVar(&c.APIName, "api-name", c.APIName, "shape-only Gradio function")
	f.StringVar(&c.Blender, "blender", c.Blender, "Blender executable")
	f.StringVar(&c.Script, "script", c.Script, "bundled Blender script")
	f.Float64Var(&c.Voxel, "voxel-size", c.Voxel, "voxel pitch in final mm")
	f.Float64Var(&c.Height, "height", c.Height, "character height in mm, excluding base")
	f.Float64Var(&c.Base, "base-diameter", c.Base, "base diameter in mm")
	f.BoolVar(&c.NoBase, "no-base", c.NoBase, "skip round base")
	f.Float64Var(&c.ThickenTarget, "thicken-target", c.ThickenTarget, "wall thickness thin regions are raised to, in mm")
	f.Float64Var(&c.ThickenThreshold, "thicken-threshold", c.ThickenThreshold, "walls thinner than this are remediated")
	f.IntVar(&c.ThickenPasses, "thicken-passes", c.ThickenPasses, "maximum thickening passes")
	f.BoolVar(&c.NoThicken, "no-thicken", c.NoThicken, "report thin walls without remediating them")
	f.BoolVar(&c.DoPrint, "print", false, "extend run through physical printing (run only)")
	f.StringVar(&c.Mesh, "mesh", "", "optimized STL to print (otherwise newest verified optimized STL)")
	f.StringVar(&c.Print.Backend, "backend", c.Print.Backend, "auto, octoprint, or serial")
	f.StringVar(&c.Print.CuraEngine, "cura-engine", c.Print.CuraEngine, "CuraEngine executable")
	f.StringVar(&c.Print.CuraDefinitions, "cura-definitions", c.Print.CuraDefinitions, "Cura resources directory containing definitions/ and extruders/")
	f.StringVar(&c.Print.Profile, "profile", c.Print.Profile, "minis Cura settings profile JSON")
	f.StringVar(&c.Print.OctoEndpoint, "octoprint", c.Print.OctoEndpoint, "OctoPrint URL")
	f.StringVar(&c.Print.KeyEnv, "octoprint-key-env", c.Print.KeyEnv, "environment variable containing API key")
	f.StringVar(&c.Print.Port, "port", c.Print.Port, "serial COM port on the host running minis")
	f.IntVar(&c.Print.Baud, "baud", c.Print.Baud, "serial baud rate")
	f.StringVar(&c.Print.Poll, "poll-interval", c.Print.Poll, "OctoPrint monitoring interval")
	f.StringVar(&c.Print.AckTimeout, "ack-timeout", c.Print.AckTimeout, "maximum wait for one serial acknowledgment (including heat waits)")
	f.StringVar(&c.Timeout, "timeout", c.Timeout, "whole command timeout, e.g. 60m")
	commit := f.Bool("commit", false, "commit this run's outputs (run only)")
	// Accept project before flags, as in minis run tabaxi --commit.
	if len(args) > 0 && args[0] != "" && args[0][0] != '-' {
		args = append(append([]string{}, args[1:]...), args[0])
	}
	if err := f.Parse(args); err != nil {
		return c, "", false, err
	}
	if f.NArg() != 1 {
		return c, "", false, fmt.Errorf("usage: minis %s <project-or-mesh> [flags]", stage)
	}
	if c.DoPrint && stage != "run" {
		return c, "", false, fmt.Errorf("--print is only supported by run; use minis print <project> directly")
	}
	if *commit && stage != "run" {
		return c, "", false, fmt.Errorf("--commit is only supported by run")
	}
	if c.ThickenPasses < 0 {
		return c, "", false, fmt.Errorf("thicken-passes must not be negative")
	}
	if !c.NoThicken && c.ThickenTarget < c.ThickenThreshold {
		return c, "", false, fmt.Errorf("thicken-target (%v) must be at least thicken-threshold (%v)", c.ThickenTarget, c.ThickenThreshold)
	}
	for _, v := range []float64{c.Voxel, c.Height, c.Base, c.ThickenTarget, c.ThickenThreshold} {
		if v <= 0 || math.IsNaN(v) || math.IsInf(v, 0) {
			return c, "", false, fmt.Errorf("dimensions must be positive finite millimeters")
		}
	}
	if d, err := time.ParseDuration(c.Timeout); err != nil || d <= 0 {
		return c, "", false, fmt.Errorf("timeout must be a positive duration")
	}
	if c.Print.Backend != "auto" && c.Print.Backend != "octoprint" && c.Print.Backend != "serial" {
		return c, "", false, fmt.Errorf("backend must be auto, octoprint, or serial")
	}
	for _, value := range []string{c.Print.Poll, c.Print.AckTimeout} {
		if d, err := time.ParseDuration(value); err != nil || d <= 0 {
			return c, "", false, fmt.Errorf("print intervals must be positive durations")
		}
	}
	if c.Print.Baud <= 0 {
		return c, "", false, fmt.Errorf("baud must be positive")
	}
	return c, f.Arg(0), *commit, nil
}

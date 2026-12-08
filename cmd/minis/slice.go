package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
)

type SliceProfile struct {
	Name             string            `json:"name"`
	Machine          string            `json:"machine_definition"`
	Extruder         string            `json:"extruder_definition"`
	Settings         map[string]string `json:"settings"`
	ExtruderSettings map[string]string `json:"extruder_settings"`
}

var executeCura = func(ctx context.Context, binary string, args, env []string) error {
	cmd := exec.CommandContext(ctx, binary, args...)
	cmd.Env = env
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

func sliceMesh(ctx context.Context, c Config, stl, output string) error {
	binary, err := exec.LookPath(c.Print.CuraEngine)
	if err != nil {
		return fmt.Errorf("CuraEngine not found; set --cura-engine: %w", err)
	}
	b, err := os.ReadFile(c.Print.Profile)
	if err != nil {
		return fmt.Errorf("slice profile: %w", err)
	}
	var profile SliceProfile
	if err = json.Unmarshal(b, &profile); err != nil {
		return err
	}
	if c.Print.CuraDefinitions == "" {
		return fmt.Errorf("set --cura-definitions to installed Cura resources (definitions/ and extruders/)")
	}
	machine := filepath.Join(c.Print.CuraDefinitions, "definitions", profile.Machine+".def.json")
	extruder := filepath.Join(c.Print.CuraDefinitions, "extruders", profile.Extruder+".def.json")
	for _, p := range []string{machine, extruder} {
		if _, err := os.Stat(p); err != nil {
			return fmt.Errorf("Cura definition missing: %w", err)
		}
	}
	if _, err := os.Stat(output); !os.IsNotExist(err) {
		return fmt.Errorf("refusing to overwrite G-code %s", output)
	}
	args := []string{"slice", "-j", machine}
	add := func(settings map[string]string) {
		keys := make([]string, 0, len(settings))
		for k := range settings {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			value := settings[k]
			for key, replacement := range profile.Settings {
				value = strings.ReplaceAll(value, "{"+key+"}", replacement)
			}
			args = append(args, "-s", k+"="+value)
		}
	}
	add(profile.Settings)
	args = append(args, "-e0", "-j", extruder)
	add(profile.ExtruderSettings)
	args = append(args, "-l", stl, "-o", output)
	search := strings.Join([]string{filepath.Join(c.Print.CuraDefinitions, "definitions"), filepath.Join(c.Print.CuraDefinitions, "extruders")}, string(os.PathListSeparator))
	env := []string{}
	for _, e := range os.Environ() {
		if !strings.HasPrefix(e, "CURA_ENGINE_SEARCH_PATH=") {
			env = append(env, e)
		}
	}
	env = append(env, "CURA_ENGINE_SEARCH_PATH="+search)
	if err = executeCura(ctx, binary, args, env); err != nil {
		return fmt.Errorf("CuraEngine slicing failed: %w", err)
	}
	if info, err := os.Stat(output); err != nil || info.Size() == 0 {
		return fmt.Errorf("CuraEngine did not create nonempty G-code")
	}
	return nil
}

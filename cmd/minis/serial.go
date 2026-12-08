package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"go.bug.st/serial"
)

type serialConnection interface {
	io.ReadWriteCloser
	SetReadTimeout(time.Duration) error
}
type serialPrinter struct {
	port   serialConnection
	cfg    PrintConfig
	buffer string
	active bool
}

func newSerialPrinter(c PrintConfig) (Printer, error) {
	port, err := serial.Open(c.Port, &serial.Mode{BaudRate: c.Baud, DataBits: 8, Parity: serial.NoParity, StopBits: serial.OneStopBit, InitialStatusBits: &serial.ModemOutputBits{DTR: false, RTS: false}})
	if err != nil {
		return nil, fmt.Errorf("open serial %s (close other serial hosts): %w", c.Port, err)
	}
	if err = port.SetReadTimeout(250 * time.Millisecond); err != nil {
		port.Close()
		return nil, err
	}
	return &serialPrinter{port: port, cfg: c}, nil
}
func (s *serialPrinter) Name() string { return "serial" }
func (s *serialPrinter) Close() error { return s.port.Close() }
func (s *serialPrinter) line(ctx context.Context) (string, error) {
	var data [512]byte
	for {
		if i := strings.IndexByte(s.buffer, '\n'); i >= 0 {
			line := strings.TrimSpace(s.buffer[:i])
			s.buffer = s.buffer[i+1:]
			return line, nil
		}
		if err := ctx.Err(); err != nil {
			return "", err
		}
		n, err := s.port.Read(data[:])
		if n > 0 {
			s.buffer += string(data[:n])
		}
		if err != nil {
			return "", err
		}
		if len(s.buffer) > 64*1024 {
			return "", fmt.Errorf("serial response line too long")
		}
	}
}
func (s *serialPrinter) command(ctx context.Context, command string) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	timeout, _ := time.ParseDuration(s.cfg.AckTimeout)
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if _, err := io.WriteString(s.port, command+"\n"); err != nil {
		return nil, err
	}
	var lines []string
	for {
		line, err := s.line(ctx)
		if err != nil {
			return lines, err
		}
		lower := strings.ToLower(line)
		if strings.HasPrefix(lower, "resend:") || strings.HasPrefix(lower, "rs ") {
			return lines, fmt.Errorf("resend requested: %s", line)
		}
		if strings.HasPrefix(lower, "error:") || strings.Contains(lower, "halted") || strings.Contains(lower, "kill()") || strings.Contains(lower, "unknown command") {
			return lines, fmt.Errorf("printer rejected command: %s", line)
		}
		if lower == "ok" || strings.HasPrefix(lower, "ok ") {
			return lines, nil
		}
		lines = append(lines, line)
		if len(lines) > 10000 {
			return lines, fmt.Errorf("excessive serial messages without acknowledgment")
		}
	}
}
func (s *serialPrinter) Ready(ctx context.Context) error {
	lines, err := s.command(ctx, "M115")
	if err != nil {
		return fmt.Errorf("firmware probe: %w", err)
	}
	if !strings.Contains(strings.Join(lines, "\n"), "FIRMWARE_NAME:") {
		return fmt.Errorf("no firmware identity reported")
	}
	// M27 cannot detect another host-streamed print. Require actual JSON job status.
	lines, err = s.command(ctx, "M408 S0")
	if err != nil {
		return fmt.Errorf("cannot verify idle: firmware needs M408 JSON status support; use OctoPrint for stock firmware: %w", err)
	}
	idle := false
	for _, line := range lines {
		var status struct {
			Status string `json:"status"`
		}
		if json.Unmarshal([]byte(line), &status) == nil {
			if status.Status != "I" {
				return fmt.Errorf("firmware reports busy/not-ready status %q", status.Status)
			}
			idle = true
		}
	}
	if !idle {
		return fmt.Errorf("firmware did not report explicit idle status I via M408; refusing to guess; use OctoPrint")
	}
	lines, err = s.command(ctx, "M27")
	if err != nil {
		return err
	}
	if !strings.Contains(strings.ToLower(strings.Join(lines, "\n")), "not sd printing") {
		return fmt.Errorf("SD status is busy or unknown")
	}
	return nil
}
func serialLines(path string) ([]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 4096), 1024*1024)
	var lines []string
	for scanner.Scan() {
		line := scanner.Text()
		if i := strings.IndexByte(line, ';'); i >= 0 {
			line = line[:i]
		}
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if strings.ContainsAny(line, "*\r\x00") || strings.HasPrefix(strings.ToUpper(line), "N") {
			return nil, fmt.Errorf("G-code must be unnumbered and without checksums/control characters")
		}
		if len(line) > 90 {
			return nil, fmt.Errorf("G-code command exceeds conservative serial line length: %.40s", line)
		}
		lines = append(lines, line)
	}
	if err = scanner.Err(); err != nil {
		return nil, err
	}
	if len(lines) == 0 {
		return nil, fmt.Errorf("empty G-code")
	}
	return lines, nil
}
func numbered(number int, line string) string {
	text := fmt.Sprintf("N%d %s", number, line)
	var checksum byte
	for i := range text {
		checksum ^= text[i]
	}
	return fmt.Sprintf("%s*%d", text, checksum)
}
func (s *serialPrinter) Print(ctx context.Context, path string, progress Progress) error {
	lines, err := serialLines(path)
	if err != nil {
		return err
	}
	if err = s.Ready(ctx); err != nil {
		return err
	}
	if _, err = s.command(ctx, "M110 N0"); err != nil {
		return err
	}
	s.active = true
	// One command in flight: a resend can only safely request that same command.
	for i, line := range lines {
		command := numbered(i+1, line)
		for attempt := 0; ; attempt++ {
			_, err = s.command(ctx, command)
			if err == nil {
				break
			}
			expected := "resend requested: Resend: " + strconv.Itoa(i+1)
			if attempt >= 2 || (!strings.EqualFold(err.Error(), expected) && !strings.EqualFold(err.Error(), "resend requested: rs "+strconv.Itoa(i+1))) {
				return fmt.Errorf("serial line %d: %w", i+1, err)
			}
		}
		if (i+1)%100 == 0 || i+1 == len(lines) {
			progress(float64(i+1)*100/float64(len(lines)), fmt.Sprintf("%d/%d lines acknowledged", i+1, len(lines)))
		}
	}
	// ok means queued, not physically complete. Drain motion before reporting success.
	for _, command := range []string{"M400", "M104 S0", "M140 S0", "M107"} {
		if _, err = s.command(ctx, command); err != nil {
			return err
		}
	}
	if err = s.Ready(ctx); err != nil {
		return fmt.Errorf("final readiness verification: %w", err)
	}
	s.active = false
	progress(100, "motion completed and heaters off")
	return nil
}
func (s *serialPrinter) Cancel(ctx context.Context) error {
	if !s.active {
		return nil
	}
	// Stop a host stream immediately, including queued moves/heating. Firmware reset required.
	if _, err := io.WriteString(s.port, "M112\n"); err != nil {
		return fmt.Errorf("emergency stop could not be delivered; inspect printer locally: %w", err)
	}
	s.active = false
	return nil
}

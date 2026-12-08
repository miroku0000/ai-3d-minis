# Validation — December 7, 2026

The initial repository commit was already public. The orchestration, optimization, and printing additions are a follow-up change.

## Automated Go checks

Passed on macOS ARM64 with Go 1.27.4:

```sh
go test -race ./...
go build ./...
go vet ./...
GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build -o /tmp/minis-windows-check.exe ./cmd/minis
```

Coverage includes the shared run/generate/optimize flow using mock Gradio HTTP responses; image upload and API parameter order; job event errors; unknown schema refusal; legacy API prefix/data templates; config and flag overrides; missing Blender; preserving failure settings; optimized output overwrite refusal; commit selection and staging checks; CuraEngine arguments; OctoPrint busy/auth rejection, upload/select/start/history completion, and cancellation restricted to the owned job; serial idle/busy/unknown states, numbered acknowledgments, motion drain, and stop command; print failure outcome recording; and no implicit print flag.

These are protocol/command tests, not a physical printer test. CuraEngine itself was not installed or executed on this host.

## Real Blender checks

A temporary official Blender 4.2.9 LTS macOS ARM64 build was used headlessly. Synthetic inputs and outputs stayed outside Git.

- STL sphere: default 0.12 mm pitch, 32 mm character, 25 mm fused base: watertight, 720 → 666,424 triangles, 33.8 mm total height (base/overlap included), no thin samples. Rechecked final adapter with 0.3 mm pitch: watertight, one connected shell, 720 → 107,760 triangles, 33.8 mm total height.
- OBJ slab: 0.4 × 8 × 32 mm, default 0.12 mm pitch, no base: watertight, 12 → 75,564 triangles, 32 mm final height. The report flagged 71,556 thin surface samples grouped into 800 spatial regions, correctly identifying the sub-0.8 mm wall.
- Auto-thickening, same OBJ slab with remediation enabled (2026-12-08): the 0.4 mm wall is raised to a final **0.97 mm** measured X dimension, converging in two passes (36,298 thin vertices displaced 0.25 mm, then 12 vertices displaced 0.08 mm). Thin samples fall from 71,556 in 800 regions to **7 in 3 regions**, worst remaining 0.78 mm at the slab edges where the inward ray runs oblique. No degenerate samples, confirming the zero readings seen on generated meshes come from those meshes and not from the measurement. Run with `--no-thicken` to reproduce the report-only numbers above.
- Tabaxi at 0.08 mm pitch, measured both ways on the same source GLB (2026-12-08): report-only gave 72,853 thin samples in 531 regions; remediation cut that to 9,794 samples in 374 regions, with the 0.01-0.4 mm band falling from 325 regions to 127. Regions reading under 0.01 mm were essentially unchanged (115 to 123), confirming they are coincident-facet artifacts of the remesh rather than walls displacement had broken -- which is why they are now counted separately instead of being displaced.
- GLB slab: configurable 40 mm height and 0.2 mm pitch, no base; verified import, optimized export, and thin-wall reporting. The final report verified 40 mm Z height, 44,028 triangles, and 1,400 thin regions.

The adapter reports connected shells and refuses a base union that leaves a new disconnected base shell. Manifold checks and sampled thickness estimates remain subject to the limitations described in the root README.

## Ruby connection configuration

Randy confirmed on December 7, 2026 that the Creality Ender-3 V3 SE is connected to ruby over USB-C on **COM6**. `minis.example.json` records `printing.serial_port: "COM6"` for this machine's example setup. Copy or override that configuration for ruby; this is not a universal CLI default, and other hosts must configure their own port.

The ruby agent is probing COM6 to confirm firmware identity and whether the firmware reports an explicit idle status required by the serial backend. Both results are **pending**. The known port does not establish firmware compatibility or printer readiness; keep the existing readiness checks enabled.

## Pending on ruby

Verify the installed Hunyuan3D-2-WinPortable/mmgp Gradio endpoint, advertised shape-only schema, and output FileData; no request was made to Randy's live generator during these checks. Confirm installed CuraEngine/resource versions and profile resolution, bed-level mesh availability, filament temperatures, and supports. Validate OctoPrint state/history APIs and the USB printer connection. Validate direct-serial firmware readiness reporting (M408 JSON idle status is required; stock firmware may lack it), acknowledgments, cancellation, and actual physical print outcomes.

No physical print was started and no tabaxi mesh was fabricated. Keep these integration checks pending until the ruby installation and printer can be exercised intentionally.

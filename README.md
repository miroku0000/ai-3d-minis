# ai-3d-minis

Randy's local pipeline for 3D-printable tabletop miniatures: **AI reference art → local image-to-3D → optimized mesh → slice → print**.

The single entry point is `minis run tabaxi`. Go orchestrates generation, downloads, mesh optimization, settings, and optional printing. Hunyuan3D is an external **local** service on ruby, reached over LAN HTTP; Go does not reimplement the model. The only Python file is the bundled Blender adapter executed by Blender's own interpreter. Everything processes locally; no hosted generation service is used.

## Build and run

Use Go 1.27.4 or newer ([Go downloads](https://go.dev/dl/)). Run from the repository root with Blender 4.2+ installed:

```sh
go build ./cmd/minis
go test ./...
go build ./...
go vet ./...
./minis run tabaxi
./minis run tabaxi --endpoint http://ruby:8080 --height 32 --voxel-size 0.12 --base-diameter 25
./minis run tabaxi --commit
```

Windows: use `minis.exe`. `--commit` makes a local Git commit of that run's results; it does not push. It refuses unrelated staged changes and files over 100 MB. G-code stays local and is excluded from result commits.

## Pipeline

1. Generate and confirm a character reference image; place it in the project. `run` starts from that confirmed image.
2. Call **Hunyuan3D 2.1 SHAPE-ONLY** on **ruby** (Windows, RTX 2070, 8 GB VRAM), using **Hunyuan3D-2-WinPortable** with **mmgp low-VRAM offloading**. Skip textures for single-color prints. Upload the reference to Gradio, submit a shape job, consume its event stream, and download the raw GLB/OBJ/STL.
3. Optimize with headless Blender, in order: voxel remesh at **0.12 mm** final-scale pitch; weld/remove loose geometry/fill boundaries/recalculate normals and verify manifold closure; **delete stray disconnected shells**; scale the character to **32 mm** height; **thicken any wall measured below 0.8 mm to 0.9 mm** and re-remesh to heal the displacement; boolean-fuse a **25 mm** round base (2 mm thick with 0.2 mm overlap); report sampled regions thinner than **0.8 mm**. `--voxel-size`, `--height`, `--base-diameter`, and `--no-base` override these defaults. Z is up; orient references/meshes accordingly. Raw model units are normalized using height so GLB meters and STL unitless coordinates are handled consistently.
4. Save raw mesh, `<name>-optimized.stl`, `<name>-optimized.json`, and `settings.json` under a unique `projects/<project>/mesh/<run>/` directory. The JSON report lists stages, triangle counts before/after, manifold results, dimensions, and thin-spot positions/thicknesses grouped into 0.8 mm spatial cells. Failed runs retain settings and partial results. **Without `--print`, stop here.** OrcaSlicer can be used to inspect, adjust scale/base, and review supports before rerunning an individual stage.
5. **Only with `minis print <project>` or `minis run <project> --print`:** slice via CuraEngine, verify printer readiness, deliver/start the G-code, monitor to completion, and save `print-result.json` with success/failure, duration, and any error. The target is a **Creality Ender-3 V3 SE**, connected to ruby by **USB-C serial COM port**. This model has no Wi-Fi.

Watertight verification checks closed, consistently oriented edge/vertex manifold topology. It is not a proof against every self-intersection or disconnected shell. The thin-wall report samples inward face-center normal rays: it flags estimated fragile regions, but cannot prove all walls are thick enough. Inspect the result in OrcaSlicer, particularly whiskers, fingers, tail, scarf, and the raised gem.

### Automatic printability remediation

Walls thinner than `--thicken-threshold` (0.8 mm) are remediated rather than merely reported: each thin vertex is pushed outward along its normal by half the shortfall, so both walls of the region meet `--thicken-target` (0.9 mm). The scalar displacement field is Laplacian-smoothed so the fix blends into surrounding geometry instead of raising a ridge, with thin vertices re-pinned to their required minimum after each smoothing pass so smoothing can never under-fix. Displacement can introduce self-intersections, so the mesh is voxel-remeshed and re-verified watertight afterwards, then rescaled to target height; up to `--thicken-passes` (2) passes run, because remeshing rebuilds vertices and can expose a region the first pass missed. `--no-thicken` restores report-only behaviour.

Two companion fixes run in the same stage. **Stray shells** — the small satellite fragments voxel remeshing leaves around whiskers and fingers — are deleted, keeping only the largest connected body: they are unprintable debris, and they also defeat the base-intersection check, which compares shell counts. **Coincident-facet samples**, where the measuring ray hits an intersecting facet at zero distance, are counted separately rather than treated as thin walls; displacing them is futile (they come back unchanged) so they are left to the remesh, and the report names them so a zero reading is never mistaken for a zero-thickness wall.

Every remediation is listed in the report's `remediations` array and echoed by the CLI, so a mesh is never quietly altered. Remediation is mechanical only: it fixes printability, not likeness. A problem that changes what the character looks like — a missing feature, a fused limb — is still reported for a human to judge, not silently papered over.

## Individual stages and configuration

```sh
./minis new my-mini
./minis generate tabaxi
./minis optimize projects/tabaxi/mesh/RAW-RUN/raw.glb --no-base
./minis print tabaxi --backend octoprint
./minis cancel tabaxi
```

`new` scaffolds reference/mesh directories, settings, and print notes without overwriting existing projects. `generate` and `optimize` are the same implementations used by `run`. Optimization writes beside its input and refuses existing outputs. `print` selects the newest optimized STL in the project and requires its complete, watertight report; use `--mesh <project-path>-optimized.stl` to select another. Keep exactly one confirmed PNG/JPG/JPEG/WebP image at `reference.png` (or an equivalent extension) or inside `reference/`.

Copy [minis.example.json](minis.example.json) to `minis.json` for machine-specific settings; `minis.json` is ignored by Git. `--config <file>` selects another config. Flags override config. `minis run --help` lists endpoint, Blender/script paths, dimensions, timeouts, and print options. Generator parameters (seed, steps, guidance, octree resolution, chunk count) are set in JSON. Default whole-command timeout is 24 hours; increase `--timeout` for longer jobs.

The Gradio client uses the documented [POST-call/GET-event-stream API](https://gradio.app/guides/querying-gradio-apps-with-curl), `/upload`, and `/info` under `api_prefix` (default `/gradio_api`). It reads the named endpoint's parameter order from `/info`, maps the reference to `image`, supplies generator parameters, and downloads returned FileData from the same server. The default endpoint/name are `http://ruby:8080` and `shape_generation`, based on the [upstream shape-only callable](https://github.com/Tencent-Hunyuan/Hunyuan3D-2.1/blob/main/gradio_app.py). These are configurable assumptions, **not verified ruby installation values**. For older Gradio use `--api-prefix ''`. If the portable pack uses a different schema, set `api_name` and `generator_parameters`, or supply an ordered `gradio_data` array with `"$reference"` in the image slot. Gradio State inputs are omitted according to its advertised API schema. Unknown required inputs fail with an explanation. References are limited to 32 MiB.

## Printing backends

CuraEngine and its matching Cura resource definitions must be installed on the host running `minis`; point `--cura-engine` to the executable and `--cura-definitions` to Cura's `resources` directory containing `definitions/` and `extruders/`. [profiles/ender3-v3-se-pla.json](profiles/ender3-v3-se-pla.json) is a minis settings profile targeting Cura's `creality_ender3v3se` and `creality_base_extruder_0` definitions, with PLA at 205°C/60°C, 0.4 mm nozzle, 0.12 mm layers, supports, and brim. Set `--profile` to customize it. Go passes machine/extruder definitions and explicit settings to the [CuraEngine CLI](https://github.com/Ultimaker/CuraEngine/blob/main/src/Application.cpp); the full Cura GUI setting-resolution stack is external. Profile temperatures, saved bed leveling (`M420 S1`), supports, and compatibility must be validated on ruby before the first physical print.

### OctoPrint

```sh
# Set OCTOPRINT_API_KEY in the environment before running.
./minis print tabaxi --backend octoprint --octoprint http://ruby:5000
./minis run tabaxi --print --backend octoprint
```

Configure the key through the environment variable named by `printing.octoprint_key_env` / `--octoprint-key-env` (default `OCTOPRINT_API_KEY`). Keys are not stored in settings/results. OctoPrint runs on a host connected to the printer over USB; the CLI communicates with that host over LAN HTTP. It checks [printer flags](https://docs.octoprint.org/en/main/api/printer.html) and job state, uploads without starting, rechecks readiness, selects the uploaded file, and sends an explicit [start command](https://docs.octoprint.org/en/main/api/job.html). It polls progress and verifies that the same uploaded file has a successful [print-history record](https://docs.octoprint.org/en/main/api/files.html) before declaring completion. Idle alone is not success. Keep host clocks synchronized for the history timestamp check.

The default `--backend auto` probes OctoPrint first. A reachable OctoPrint server is used; authentication errors, busy/disconnected printers, and protocol errors fail instead of switching hosts. Only an unreachable server permits fallback to the configured serial port. The CLI monitors to completion; OctoPrint itself can continue a print if the CLI connection is lost.

### Direct serial

```sh
# Run on ruby itself (COM3 is an example; use the actual COM port).
./minis print tabaxi --backend serial --port COM3 --baud 115200
```

Direct serial uses Go's cross-platform serial library, one numbered/checksummed command at a time, and waits for the firmware's `ok`. It reports acknowledged lines/percentage, handles same-line resend requests conservatively, waits for `M400` motion completion, and turns heaters/fan off. The **host must stay connected and awake for the whole print**. Close other serial hosts; keep the printer's USB connection dedicated to this controller.

**Firmware readiness:** `M115` identity and `M27` SD status alone cannot prove a USB job is idle, so readiness never rests on them alone. Two explicit proofs are accepted, and readiness fails closed before any heating or motion when neither is available:

1. **RepRap status contract** — an `M408 S0` JSON status of `I`. Busy/paused/error status fails outright and never falls back.
2. **Stock Marlin fallback** — firmware without `M408` (the Ender-3 V3 SE answers `echo:Unknown command`) must report `Not SD printing` *and* an `M105` temperature report in which every heater target is zero. An unparsable or missing `M105` report is not proof of idle and is rejected.

Verified on ruby against Marlin V1.0.9_F401 (Ender-3 V3 SE, COM6). The CLI never assumes an `ok` means idle. [Marlin's host protocol](https://marlinfw.org/docs/features/host_interface.html) documents acknowledgments; [RepRap's status contract](https://www.reprap.org/wiki/RepRap_Firmware_Status_responses) defines the separate readiness response.

### Cancellation and outcomes

Press Ctrl-C or run `minis cancel <project>` from the same checkout on the controller host. A project lock prevents duplicate local controllers and carries cancellation requests. OctoPrint cancellation targets only the uploaded job. Serial cancellation sends **M112 emergency stop** to stop queued movement/heating; reset the printer afterward. Firmware emergency-parser support affects how quickly M112 is acted on; a broken USB connection may prevent delivery. Cancellation delivery errors are recorded for local inspection. A killed/crashed controller may leave `.print-lock`; verify the printer is stopped before removing a stale lock manually. Force-killing a process cannot record a final outcome.

Outcomes are recorded under `<mesh-run>/print-<timestamp>/print-result.json`; generated `print.gcode` is local and ignored. Records include status, duration, backend, selected STL/profile, and failure/cancellation details. Busy, disconnected, and unverifiable readiness states never start a print. Starting is announced explicitly in the console. A successful protocol outcome describes reported machine completion, not visual print quality; add photos and quality notes to `print-results.md`.

## Project layout

```text
cmd/minis/                  Go orchestrator, clients, and tests
scripts/optimize.py          Bundled Blender-only adapter
profiles/                   CuraEngine settings targets
minis.example.json          Config example (copy to ignored minis.json)
projects/<name>/
  README.md                 Character notes and status
  reference.png             Or reference/ containing a confirmed image
  settings.md               Human notes: generator, scale, base decisions
  print-results.md          Photos, quality, and lessons
  mesh/<run>/
    raw.glb                 Or raw.obj / raw.stl
    raw-optimized.stl
    raw-optimized.json
    settings.json           Effective settings, generator outputs, stage outcome
    print-<timestamp>/
      print.gcode           Local only, ignored
      print-result.json
docs/                       Slicer and print lessons learned
```

Meshes can be large. **Files over GitHub's 100 MB limit do not belong in the repository.** Keep the printable export, not every intermediate; archive large/raw intermediates outside Git. `--commit` enforces a conservative 100,000,000-byte policy and leaves oversized results local without staging them.

## Verification status

Go build, vet, and automated HTTP/serial protocol tests run locally. Tests use mock Gradio/OctoPrint and serial responses, without starting physical prints. The Blender adapter is exercised separately with a real Blender binary and synthetic geometry; see [docs/validation.md](docs/validation.md).

**Pending ruby install/hardware verification:** the portable pack's exact Gradio prefix, function schema, output format and low-VRAM settings; installed Blender/CuraEngine versions and resolved Cura profile; OctoPrint endpoint/key and printer connection; direct serial firmware readiness support and physical success/cancel behavior. No tabaxi mesh or physical print has been generated by repository setup. Missing tools and incompatible API/firmware contracts produce clear errors rather than fabricated success.

## License

MIT for Randy's own work product; see [LICENSE](LICENSE). External tools, models, weights, and Cura resource definitions retain their own licenses and are not bundled.

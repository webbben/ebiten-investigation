# ebiten-slow-image-loading

Minimal reproduction for the Ebitengine v2.10 image-loading slowdown reported in
[webbben/ancientrome#211](https://github.com/webbben/ancientrome/issues/211).

Loading images from a background goroutine is about **33× slower** on Ebitengine
v2.10 than on v2.9.3 when vsync is on. Turning vsync off during the load, or doing
the same work on the main thread, removes the slowdown. The cause is lock
contention on Ebitengine's internal atlas mutex, which v2.10 holds across the
synchronous end-of-frame present.

## Reproduce

```bash
# The slow case: background image loading, vsync on.
go run . -work=load -mode=goroutine -vsync=true -n=300

# The fast controls.
go run . -work=load -mode=goroutine -vsync=false -n=300
go run . -work=load -mode=update    -vsync=true  -n=300
```

Run the whole matrix (3 versions × 2 locations × 3 workloads × vsync on/off):

```bash
./run-matrix.sh          # writes results.csv
```

## Results

Measured on an Apple Silicon Mac, macOS, Go 1.25.0, 120 Hz display, 128×128
images, `n=300`, window 1280×720. Times are per image.

| Ebitengine | vsync | where | avg | total | notes |
|---|---|---|---|---|---|
| v2.9.3 | on | goroutine | 248 µs | 75 ms | baseline |
| v2.9.3 | off | goroutine | 248 µs | 75 ms | vsync has no effect |
| v2.10.0 | on | goroutine | **8.25 ms** | 2.48 s | ~33× slower |
| v2.10.0 | off | goroutine | 454 µs | 136 ms | |
| v2.10.6 | on | goroutine | **8.31 ms** | 2.49 s | ~33× slower |
| v2.10.6 | off | goroutine | 433 µs | 130 ms | |
| v2.10.6 | on | update | 225 µs | 68 ms | main thread, in-frame |
| v2.10.6 | on | goroutine | **9.21 ms** | 2.76 s | OpenGL backend, same result |

The bottleneck is inside `ebiten.NewImageFromImage`, which is just
`NewImage` + `WritePixels`. Splitting the load into steps shows it clearly:

| Ebitengine | vsync | where | `NewImageFromImage` step |
|---|---|---|---|
| v2.9.3 | on | goroutine | 9.5 µs |
| v2.10.0 | on | goroutine | 7.52 ms |
| v2.10.6 | on | goroutine | 7.55 ms |
| v2.10.6 | off | goroutine | 113 µs |
| v2.10.6 | on | update | 10.1 µs |

`avg_decode_us` (~0.2–0.6 ms) is the PNG decode and does not change much between
versions; `avg_scan_us` is the `IsImageEmpty`-style alpha scan.

## Mutex profile confirms it

```bash
go run . -work=load -mode=goroutine -vsync=true  -n=300 -mutexprofile=mutex_on.prof
go run . -work=load -mode=goroutine -vsync=false -n=300 -mutexprofile=mutex_off.prof
go tool pprof -top -nodecount=10 mutex_on.prof
```

v2.10.0, vsync on (2.19 s of total delay):

```text
     2.19s 99.90%  sync.(*Mutex).Unlock
         0     0%  github.com/hajimehoshi/ebiten/v2/internal/atlas.SwapBuffers
         0     0%  .../internal/ui.(*context).swapBuffersOrWait
         0     0%  .../internal/ui.(*context).updateFrame
```

v2.10.6, vsync off (31.7 ms total delay, 69× less):

```text
   27.26ms 85.97%  sync.(*Mutex).Unlock
         0     0%  .../internal/atlas.FlushCommands
   0.99ms  3.13%  .../ebiten/v2/internal/atlas.(*Image).WritePixels
```

The delay is attributed to the unlock performed by the main-thread frame path,
with the background loader blocked in `atlas.(*Image).WritePixels`.

## Mechanism

`(*atlas.Image).WritePixels` takes `atlas.backendsM` on every call
(`internal/atlas/image.go`). When called outside `BeginFrame`/`EndFrame` — i.e.
from a load goroutine — it copies the pixels, appends a deferred function, and
returns; all of that is cheap, but the mutex acquisition is not.

In v2.10 the main thread holds `backendsM` while flushing and presenting:

- v2.10.0: `atlas.SwapBuffers` locks `backendsM` and calls
  `graphicscommand.FlushCommands` inside the lock (`internal/atlas/image.go:894`).
- v2.10.6: `atlas.FlushCommands` does the same (`internal/atlas/image.go:894`).

`graphicscommand` makes that flush synchronous exactly when vsync is on
(`internal/graphicscommand/commandqueue.go:230`:

```go
if mode == graphicsdriver.FlushModePresent && isVsyncEnabled() {
    sync = true
}
```

so the main thread waits for the present while holding `backendsM`, and the
loader blocks for roughly one display frame per `WritePixels` call.

In v2.9.3, `atlas.SwapBuffers` released `backendsM` before calling
`restorable.SwapBuffers` (`internal/atlas/image.go:784-797`), so the loader never
waited on the present.

### Why `-work=load` and not just writes?

The stall only shows up when the background work is still running while the main
thread presents. A tight `WritePixels` loop finishes in a few frames and mostly
runs in the gaps, so its average stays low. `-work=load` adds ~0.5 ms of decoding
per iteration, which keeps the loader alive across frames. Once each
`WritePixels` lands during the present, the loader settles into roughly one write
per frame — exactly what the game saw (≈10 ms per `LoadImage`).

## Flags

| Flag | Default | Meaning |
|---|---|---|
| `-mode` | `goroutine` | `goroutine` (background) or `update` (main thread) |
| `-work` | `write` | `write` (pre-created images), `fresh` (NewImage + WritePixels), `load` (PNG decode + NewImageFromImage + alpha scan) |
| `-vsync` | `true` | enable vsync |
| `-n` | `2000` | number of images |
| `-w`, `-h` | `128` | image size |
| `-images` | `16` | images to cycle through for `-work=write` |
| `-warmup` | `30` | frames before the benchmark starts |
| `-scan` | `true` | run the `IsImageEmpty`-style scan in `-work=load` |
| `-drawload` | `0` | extra full-screen draws per frame |
| `-winw`, `-winh` | `1280`, `720` | window size |
| `-asset` | | PNG for `-work=load` (default: generated in a temp dir) |
| `-mutexprofile`, `-cpuprofile` | | write pprof profiles |

`EBITENGINE_GRAPHICS_LIBRARY=opengl` works for backend comparisons.

## Status

This is an investigation reproducer; it changes nothing in Ebitengine or
ancient-rome. A workaround (disable vsync for the duration of an async load) is
already applied in the game. Possible next step: report upstream with these
numbers and the mutex profile.

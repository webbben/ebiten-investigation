// Command ebiten-slow-image-loading is a minimal reproduction for the Ebitengine
// v2.10 image-loading slowdown reported in
// https://github.com/webbben/ancientrome/issues/211.
//
// # Hypothesis under test
//
// In v2.10, the internal atlas mutex (atlas.backendsM) is held across the
// synchronous end-of-frame flush. In v2.9.3 it was released before the flush.
// (*atlas.Image).WritePixels takes that mutex on every call. When it is called
// outside BeginFrame/EndFrame - i.e. from a loading goroutine - it only copies
// the pixels and appends a deferred function, but it still has to acquire the
// mutex. If the main thread holds backendsM while presenting a frame, the
// background loader blocks for up to one frame per write.
//
// Workloads (-work):
//
//	write  pre-created images + WritePixels (isolates the write path)
//	fresh  ebiten.NewImage + WritePixels per item, like NewImageFromImage
//	load   decode a PNG + ebiten.NewImageFromImage + alpha scan, like the game
//
// Locations (-mode):
//
//	goroutine  a background goroutine, like the game's async load function
//	update     inside Update, on the main thread and in-frame (control)
//
// See README.md for the expected result matrix and run-matrix.sh to collect it.
package main

import (
	"flag"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"log"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"runtime/pprof"
	"sort"
	"sync/atomic"
	"time"

	"github.com/hajimehoshi/ebiten/v2"
	"github.com/hajimehoshi/ebiten/v2/ebitenutil"
)

type modeKind string

const (
	modeGoroutine modeKind = "goroutine"
	modeUpdate    modeKind = "update"
)

type workKind string

const (
	workWrite workKind = "write"
	workFresh workKind = "fresh"
	workLoad  workKind = "load"
)

var (
	flagMode       = flag.String("mode", string(modeGoroutine), "where the work runs: goroutine|update")
	flagWork       = flag.String("work", string(workWrite), "what the work is: write|fresh|load")
	flagVsync      = flag.Bool("vsync", true, "enable vsync")
	flagN          = flag.Int("n", 2000, "number of images to load/write")
	flagImages     = flag.Int("images", 16, "images to cycle through (work=write)")
	flagW          = flag.Int("w", 128, "image width")
	flagH          = flag.Int("h", 128, "image height")
	flagWarmup     = flag.Int("warmup", 30, "frames to wait before starting the benchmark")
	flagScan       = flag.Bool("scan", true, "scan every pixel for transparency, like IsImageEmpty does (work=load)")
	flagDrawLoad   = flag.Int("drawload", 0, "extra full-screen draws per frame to make the GPU busy")
	flagWinW       = flag.Int("winw", 1280, "window width")
	flagWinH       = flag.Int("winh", 720, "window height")
	flagAsset      = flag.String("asset", "", "PNG used by work=load (default: generated in a temp dir)")
	flagMutexProf  = flag.String("mutexprofile", "", "write a mutex profile to this path")
	flagCPUProfile = flag.String("cpuprofile", "", "write a CPU profile to this path")
)

type Game struct {
	mode   modeKind
	work   workKind
	n      int
	w, h   int
	warmup int
	scan   bool

	pix      []byte
	imgs     []*ebiten.Image // pre-created (work=write) or retained (fresh/load)
	asset    string
	tmpDir   string
	drawLoad int
	big      *ebiten.Image
	winW     int
	winH     int

	frame  int
	start  time.Time
	writes atomic.Int64
	done   atomic.Bool
	total  atomic.Int64 // nanoseconds
	durs   []time.Duration

	stepDecode atomic.Int64
	stepNew    atomic.Int64
	stepScan   atomic.Int64

	wallStart time.Time
}

func main() {
	flag.Parse()

	mode := modeKind(*flagMode)
	switch mode {
	case modeGoroutine, modeUpdate:
	default:
		log.Fatalf("unknown -mode %q (want goroutine|update)", *flagMode)
	}
	work := workKind(*flagWork)
	switch work {
	case workWrite, workFresh, workLoad:
	default:
		log.Fatalf("unknown -work %q (want write|fresh|load)", *flagWork)
	}
	if *flagN <= 0 {
		log.Fatalf("-n must be > 0")
	}
	if *flagImages <= 0 {
		log.Fatalf("-images must be > 0")
	}

	if *flagMutexProf != "" {
		runtime.SetMutexProfileFraction(1)
	}
	if *flagCPUProfile != "" {
		f, err := os.Create(*flagCPUProfile)
		if err != nil {
			log.Fatal(err)
		}
		if err := pprof.StartCPUProfile(f); err != nil {
			log.Fatal(err)
		}
		defer func() {
			pprof.StopCPUProfile()
			_ = f.Close()
		}()
	}

	ebiten.SetVsyncEnabled(*flagVsync)

	g := &Game{
		mode:     mode,
		work:     work,
		n:        *flagN,
		w:        *flagW,
		h:        *flagH,
		warmup:   *flagWarmup,
		scan:     *flagScan,
		drawLoad: *flagDrawLoad,
		winW:     *flagWinW,
		winH:     *flagWinH,
		durs:     make([]time.Duration, *flagN),
	}
	g.pix = solidPixels(g.w, g.h, color.RGBA{R: 120, G: 140, B: 160, A: 255})

	if g.drawLoad > 0 {
		g.big = ebiten.NewImage(2048, 2048)
		g.big.WritePixels(solidPixels(2048, 2048, color.RGBA{R: 60, G: 90, B: 120, A: 255}))
	}

	if g.work == workLoad {
		g.asset = *flagAsset
		if g.asset == "" {
			dir, err := os.MkdirTemp("", "ebiten-repro-*")
			if err != nil {
				log.Fatal(err)
			}
			g.tmpDir = dir
			g.asset = filepath.Join(dir, "tile.png")
			if err := writeTestPNG(g.asset, g.w, g.h); err != nil {
				log.Fatal(err)
			}
		}
	}

	if g.work == workWrite {
		g.imgs = make([]*ebiten.Image, *flagImages)
		for i := range g.imgs {
			g.imgs[i] = ebiten.NewImage(g.w, g.h)
		}
	}

	fmt.Printf("ebiten image loading repro\n")
	fmt.Printf("  mode=%s work=%s vsync=%v n=%d images=%d scan=%v size=%dx%d warmup=%d drawload=%d window=%dx%d\n",
		g.mode, g.work, *flagVsync, g.n, *flagImages, g.scan, g.w, g.h, g.warmup, g.drawLoad, g.winW, g.winH)
	fmt.Printf("  go=%s GOOS=%s GOARCH=%s ebiten=%s\n",
		runtime.Version(), runtime.GOOS, runtime.GOARCH, ebitenVersion())

	ebiten.SetWindowSize(g.winW, g.winH)
	ebiten.SetWindowTitle("ebiten image loading repro")
	g.wallStart = time.Now()
	err := ebiten.RunGame(g)
	if g.tmpDir != "" {
		_ = os.RemoveAll(g.tmpDir)
	}
	if err != nil {
		log.Fatal(err)
	}

	if *flagMutexProf != "" {
		f, err := os.Create(*flagMutexProf)
		if err != nil {
			log.Fatal(err)
		}
		if err := pprof.Lookup("mutex").WriteTo(f, 0); err != nil {
			log.Fatal(err)
		}
		_ = f.Close()
		fmt.Printf("mutex profile written to %s\n", *flagMutexProf)
	}

	g.report(ebitenVersion(), *flagVsync)
}

func (g *Game) report(version string, vsync bool) {
	total := time.Duration(g.total.Load())
	n := int(g.writes.Load())
	if n == 0 {
		fmt.Println("RESULT no work completed")
		return
	}

	ds := make([]time.Duration, n)
	copy(ds, g.durs[:n])
	sort.Slice(ds, func(i, j int) bool { return ds[i] < ds[j] })

	var sum time.Duration
	for _, d := range ds {
		sum += d
	}
	avg := sum / time.Duration(n)
	p := func(q float64) time.Duration {
		return ds[int(math.Round(q*float64(n-1)))]
	}
	us := func(d time.Duration) float64 { return float64(d) / float64(time.Microsecond) }

	fmt.Printf("\nRESULT ebiten=%s mode=%s work=%s vsync=%v n=%d total_ms=%.1f avg_us=%.1f p50_us=%.1f p90_us=%.1f p99_us=%.1f max_us=%.1f frames=%d wall_ms=%.1f\n",
		version, g.mode, g.work, vsync, n, float64(total)/float64(time.Millisecond),
		us(avg), us(p(0.50)), us(p(0.90)), us(p(0.99)), us(ds[n-1]),
		g.frame, float64(time.Since(g.wallStart))/float64(time.Millisecond))
	if g.work == workLoad {
		fmt.Printf("STEPS avg_decode_us=%.1f avg_newimage_us=%.1f avg_scan_us=%.1f\n",
			us(time.Duration(g.stepDecode.Load())/time.Duration(n)),
			us(time.Duration(g.stepNew.Load())/time.Duration(n)),
			us(time.Duration(g.stepScan.Load())/time.Duration(n)))
	}
}

func (g *Game) Update() error {
	g.frame++

	if g.done.Load() {
		return ebiten.Termination
	}
	if g.frame < g.warmup {
		return nil
	}

	if g.frame == g.warmup {
		g.start = time.Now()
		fmt.Printf("benchmark start at frame %d\n", g.frame)
		if g.mode == modeGoroutine {
			go g.runBackground()
		}
	}

	if g.mode == modeUpdate {
		g.runUpdate()
	}

	step := int64(max(1, g.n/5))
	if done := g.writes.Load(); done > 0 && done%step == 0 && done != int64(g.n) {
		fmt.Printf("  progress: %d/%d elapsed=%s\n", done, g.n, time.Since(g.start))
	}
	return nil
}

// runBackground performs the workload on a non-main goroutine, like the game's
// async load function.
func (g *Game) runBackground() {
	var keep []*ebiten.Image
	for i := 0; i < g.n; i++ {
		t0 := time.Now()
		g.doOne(i, &keep)
		g.durs[i] = time.Since(t0)
		g.writes.Add(1)
	}
	runtime.KeepAlive(keep)
	g.total.Store(time.Since(g.start).Nanoseconds())
	g.done.Store(true)
}

// runUpdate does the same work inside Update, on the main thread and in-frame.
// All iterations run in one tick so the comparison is not spread over frames.
func (g *Game) runUpdate() {
	var keep []*ebiten.Image
	for i := int(g.writes.Load()); i < g.n; i++ {
		t0 := time.Now()
		g.doOne(i, &keep)
		g.durs[i] = time.Since(t0)
		g.writes.Add(1)
	}
	runtime.KeepAlive(keep)
	g.total.Store(time.Since(g.start).Nanoseconds())
	g.done.Store(true)
}

func (g *Game) doOne(i int, keep *[]*ebiten.Image) {
	switch g.work {
	case workWrite:
		g.imgs[i%len(g.imgs)].WritePixels(g.pix)

	case workFresh:
		img := ebiten.NewImage(g.w, g.h)
		img.WritePixels(g.pix)
		*keep = append(*keep, img)

	case workLoad:
		f, err := os.Open(g.asset)
		if err != nil {
			log.Fatal(err)
		}
		t0 := time.Now()
		decoded, _, err := image.Decode(f)
		_ = f.Close()
		if err != nil {
			log.Fatal(err)
		}
		g.stepDecode.Add(int64(time.Since(t0)))

		t1 := time.Now()
		img := ebiten.NewImageFromImage(decoded)
		g.stepNew.Add(int64(time.Since(t1)))

		t2 := time.Now()
		if g.scan {
			_ = isEmpty(decoded)
		}
		g.stepScan.Add(int64(time.Since(t2)))
		*keep = append(*keep, img)
	}
}

func (g *Game) Draw(screen *ebiten.Image) {
	if g.drawLoad > 0 {
		b := g.big.Bounds()
		for i := 0; i < g.drawLoad; i++ {
			op := &ebiten.DrawImageOptions{}
			op.GeoM.Scale(float64(g.winW)/float64(b.Dx()), float64(g.winH)/float64(b.Dy()))
			op.ColorScale.Scale(1, 1, 1, 0.05)
			screen.DrawImage(g.big, op)
		}
	}

	done := g.writes.Load()
	var elapsed time.Duration
	if !g.start.IsZero() {
		elapsed = time.Since(g.start)
		if g.done.Load() {
			elapsed = time.Duration(g.total.Load())
		}
	}
	msg := fmt.Sprintf("mode=%s work=%s vsync=%v\n%d/%d\nelapsed=%s\nTPS=%.1f FPS=%.1f",
		g.mode, g.work, ebiten.IsVsyncEnabled(), done, g.n, elapsed, ebiten.ActualTPS(), ebiten.ActualFPS())
	ebitenutil.DebugPrint(screen, msg)
}

func (g *Game) Layout(outsideWidth, outsideHeight int) (int, int) {
	return g.winW, g.winH
}

// isEmpty mirrors 2d-game-engine's IsImageEmpty: a full scan of the decoded
// image for any non-transparent pixel.
func isEmpty(img image.Image) bool {
	b := img.Bounds()
	if b.Dx() == 0 || b.Dy() == 0 {
		return true
	}
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			_, _, _, a := img.At(x, y).RGBA()
			if a != 0 {
				return false
			}
		}
	}
	return true
}

func solidPixels(w, h int, c color.RGBA) []byte {
	pix := make([]byte, w*h*4)
	for i := 0; i < len(pix); i += 4 {
		pix[i+0] = c.R
		pix[i+1] = c.G
		pix[i+2] = c.B
		pix[i+3] = c.A
	}
	return pix
}

// writeTestPNG writes a textured PNG so work=load has something non-trivial to
// decode. A gradient plus pattern compresses less than a solid colour.
func writeTestPNG(path string, w, h int) error {
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetNRGBA(x, y, color.NRGBA{
				R: uint8((x * 255) / max(1, w-1)),
				G: uint8((y * 255) / max(1, h-1)),
				B: uint8((x*y*31 + x*17 + y*13) & 0xff),
				A: 255,
			})
		}
	}
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	return png.Encode(f, img)
}

// ebitenVersion reports the module version this binary was built with.
func ebitenVersion() string {
	if bi, ok := debug.ReadBuildInfo(); ok {
		for _, m := range bi.Deps {
			if m.Path == "github.com/hajimehoshi/ebiten/v2" {
				return m.Version
			}
		}
	}
	return "unknown"
}

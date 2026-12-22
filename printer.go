package main

import (
	"errors"
	"fmt"
	"image"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"
)

// This prints black and white labels on the
// S1 Bluetooth printers, which understand ESC/POS with a few commands of their own.

const (
	printDensity = 12 // 1-15, higher is darker
	printSpeed   = 3  // 1-5, lower is darker
	printChunk   = 32 // the printer takes the picture in blocks of this many lines
)

type printStep struct {
	data  []byte
	pause time.Duration // the printer needs a moment after some commands
}

// printJob is everything to send to print one label on continuous paper.
func printJob(img *image.Paletted) []printStep {
	steps := []printStep{
		{[]byte{0x10, 0xFF, 0xF1, 0x03}, 100 * time.Millisecond},        // enable
		{make([]byte, 12), 100 * time.Millisecond},                      // wake up
		{[]byte{0x1F, 0x80, 0x01, 0x10}, 50 * time.Millisecond},         // continuous paper
		{[]byte{0x1B, 0x4E, 0x04, printDensity}, 50 * time.Millisecond}, // darkness
		{[]byte{0x1B, 0x4E, 0x0D, printSpeed}, 50 * time.Millisecond},   // speed
	}
	header, raster := rasterize(img)
	steps = append(steps, printStep{header, 10 * time.Millisecond})
	for len(raster) > 0 {
		n := min(int(header[4])*printChunk, len(raster))
		steps = append(steps, printStep{raster[:n], 5 * time.Millisecond})
		raster = raster[n:]
	}
	return append(steps,
		printStep{[]byte{0x1B, 0x4A, 0x70}, 0},       // feed past the tear bar
		printStep{[]byte{0x10, 0xFF, 0xF1, 0x45}, 0}) // end of job
}

// rasterize packs the picture for the command GS v 0: a bit per dot, 1 is black.
// The height is filled up to whole blocks, with one empty block added.
func rasterize(img *image.Paletted) (header, raster []byte) {
	width, height := img.Rect.Dx(), img.Rect.Dy()
	perLine := (width + 7) / 8
	lines := (height+printChunk-1)/printChunk*printChunk + printChunk
	raster = make([]byte, perLine*lines)
	for y := range height {
		for x := range width {
			if img.Pix[y*img.Stride+x] == 1 {
				raster[y*perLine+x/8] |= 0x80 >> (x % 8)
			}
		}
	}
	header = []byte{0x1D, 0x76, 0x30, 0x00, byte(perLine), byte(perLine >> 8), byte(lines), byte(lines >> 8)}
	return header, raster
}

func sendLabels(w io.Writer, labels []*image.Paletted) error {
	for _, img := range labels {
		for _, step := range printJob(img) {
			if _, err := w.Write(step.data); err != nil {
				return err
			}
			time.Sleep(step.pause)
		}
	}
	return nil
}

// dialPrinter connects over classic Bluetooth (RFCOMM). The printer has to be paired
// with this computer already.
func dialPrinter(mac net.HardwareAddr) (io.WriteCloser, error) {
	fd, err := unix.Socket(unix.AF_BLUETOOTH, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, unix.BTPROTO_RFCOMM)
	if err != nil {
		return nil, fmt.Errorf("bluetooth is not available: %w", err)
	}
	fail := func(err error) (io.WriteCloser, error) {
		unix.Close(fd)
		return nil, err
	}
	// Low security reuses the existing pairing instead of asking for it again.
	// The value is struct bt_security: level, key size.
	const btSecurity, btSecurityLow = 4, 1
	if err := unix.SetsockoptString(fd, unix.SOL_BLUETOOTH, btSecurity, string([]byte{btSecurityLow, 0})); err != nil {
		return fail(err)
	}
	// Applies to connecting too, so a printer that is off does not block for long.
	if err := unix.SetsockoptTimeval(fd, unix.SOL_SOCKET, unix.SO_SNDTIMEO, &unix.Timeval{Sec: 15}); err != nil {
		return fail(err)
	}
	addr := &unix.SockaddrRFCOMM{Channel: 1}
	for i, b := range mac {
		addr.Addr[len(mac)-1-i] = b // the kernel wants the address backwards
	}
	if err := unix.Connect(fd, addr); err != nil {
		return fail(fmt.Errorf("connecting to %s: %w", mac, err))
	}
	return os.NewFile(uintptr(fd), "printer"), nil
}

type Printer struct {
	Name    string `json:"name"`
	Address string `json:"address"`

	mac net.HardwareAddr
}

// loadPrinters reads printers.json. The file is optional.
func loadPrinters(dir string) ([]Printer, error) {
	var printers []Printer
	err := readJSON(filepath.Join(dir, "printers.json"), &printers)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	for i, p := range printers {
		mac, err := net.ParseMAC(p.Address)
		if err != nil || len(mac) != 6 || p.Name == "" {
			return nil, fmt.Errorf("printers.json: %q needs a name and an address like 00:11:22:33:44:55", p.Name)
		}
		printers[i].mac = mac
	}
	return printers, nil
}

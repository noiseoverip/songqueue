package main

import (
	"bufio"
	"errors"
	"io"
	"time"

	"github.com/tcolgate/mp3"
)

// mp3Duration validates that r contains MPEG audio and returns its duration
// in seconds by walking all frames (works for both CBR and VBR files).
func mp3Duration(r io.Reader) (float64, error) {
	br := bufio.NewReaderSize(r, 64<<10)

	// Skip a leading ID3v2 tag: embedded artwork could otherwise contain
	// bytes that look like frame sync words.
	if hdr, err := br.Peek(10); err == nil && string(hdr[:3]) == "ID3" {
		size := int64(hdr[6]&0x7f)<<21 | int64(hdr[7]&0x7f)<<14 | int64(hdr[8]&0x7f)<<7 | int64(hdr[9]&0x7f)
		if hdr[5]&0x10 != 0 { // footer present
			size += 10
		}
		if _, err := io.CopyN(io.Discard, br, 10+size); err != nil {
			return 0, errors.New("not a valid mp3 file (truncated ID3 tag)")
		}
	}

	d := mp3.NewDecoder(br)
	var (
		f       mp3.Frame
		skipped int
		total   time.Duration
		frames  int
	)
	for {
		err := d.Decode(&f, &skipped)
		if err != nil {
			if frames > 0 && (errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)) {
				break
			}
			if frames >= 10 {
				break // tolerate trailing garbage (e.g. ID3v1 tag)
			}
			return 0, errors.New("not a valid mp3 file")
		}
		if frames == 0 && skipped > 8192 {
			return 0, errors.New("not a valid mp3 file (no audio frames at start)")
		}
		// Real MPEG audio frames follow each other directly; random data
		// only produces isolated false sync words.
		if frames > 0 && frames < 10 && skipped > 0 {
			return 0, errors.New("not a valid mp3 file")
		}
		total += f.Duration()
		frames++
	}
	if frames < 10 {
		return 0, errors.New("not a valid mp3 file (too few audio frames)")
	}
	return total.Seconds(), nil
}

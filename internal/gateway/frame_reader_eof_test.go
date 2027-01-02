package gateway

import (
	"errors"
	"io"
	"strings"
	"testing"
)

func TestFrameReaderDeliversUnterminatedTailBeforeEOF(t *testing.T) {
	r := newFrameReader(strings.NewReader("line1\npartial-tail"), 64)
	data, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if string(data) != "line1\npartial-tail" {
		t.Fatalf("data = %q, want %q", string(data), "line1\npartial-tail")
	}

	r2 := newFrameReader(strings.NewReader("tail"), 64)
	buf := make([]byte, 2)
	var out []byte
	for {
		n, err := r2.Read(buf)
		out = append(out, buf[:n]...)
		if err != nil {
			if !errors.Is(err, io.EOF) {
				t.Fatalf("small-buffer read error: %v", err)
			}
			break
		}
	}
	if string(out) != "tail" {
		t.Fatalf("small-buffer data = %q, want tail", string(out))
	}
}

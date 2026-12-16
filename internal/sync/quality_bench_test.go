package sync

import (
	"bytes"
	"compress/gzip"
	"strings"
	"testing"
)

func BenchmarkQualityReadGzip(b *testing.B) {
	payload := []byte(strings.Repeat("synthetic sync content 检索\n", 8192))
	var compressed bytes.Buffer
	writer := gzip.NewWriter(&compressed)
	if _, err := writer.Write(payload); err != nil {
		b.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		b.Fatal(err)
	}
	b.SetBytes(int64(len(payload)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		decoded, err := readGzipStream(bytes.NewReader(compressed.Bytes()))
		if err != nil || !bytes.Equal(decoded, payload) {
			b.Fatalf("roundtrip mismatch: %v", err)
		}
	}
}

package sync

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"os"
	gosync "sync"
)

const (
	maxSyncJSONBytes     = 8 << 20
	maxPooledJSONBufSize = 1 << 20
)

var (
	osCreateFile      = os.Create
	gzipWriterFactory = func(f *os.File) gzipWriter { return gzip.NewWriter(f) }

	gzipReaderPool = gosync.Pool{}
	jsonBufPool    = gosync.Pool{
		New: func() any {
			return bytes.NewBuffer(make([]byte, 0, 32<<10))
		},
	}
)

type gzipWriter interface {
	Write(p []byte) (n int, err error)
	Close() error
}

func acquireGzipReader(r io.Reader) (*gzip.Reader, error) {
	if pooled := gzipReaderPool.Get(); pooled != nil {
		gz := pooled.(*gzip.Reader)
		if err := gz.Reset(r); err != nil {
			gzipReaderPool.Put(gz)
			return nil, err
		}
		return gz, nil
	}
	return gzip.NewReader(r)
}

func releaseGzipReader(gz *gzip.Reader) {
	_ = gz.Close()
	gzipReaderPool.Put(gz)
}

func checkJSONSize(data []byte) error {
	if len(data) > maxSyncJSONBytes {
		return fmt.Errorf("sync JSON exceeds %d-byte limit; split the data into smaller chunks", maxSyncJSONBytes)
	}
	return nil
}

func readLimitedJSON(r io.Reader) ([]byte, error) {
	buf := jsonBufPool.Get().(*bytes.Buffer)
	buf.Reset()
	_, err := io.Copy(buf, io.LimitReader(r, maxSyncJSONBytes+1))
	if err != nil {
		if buf.Cap() <= maxPooledJSONBufSize {
			buf.Reset()
			jsonBufPool.Put(buf)
		}
		return nil, err
	}
	raw := buf.Bytes()
	if err := checkJSONSize(raw); err != nil {
		if buf.Cap() <= maxPooledJSONBufSize {
			buf.Reset()
			jsonBufPool.Put(buf)
		}
		return nil, err
	}
	out := make([]byte, len(raw))
	copy(out, raw)
	if buf.Cap() <= maxPooledJSONBufSize {
		buf.Reset()
		jsonBufPool.Put(buf)
	}
	return out, nil
}

func writeGzip(path string, data []byte) error {
	if err := checkJSONSize(data); err != nil {
		return err
	}
	f, err := osCreateFile(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return writeGzipFile(f, data)
}

func writeGzipFile(f *os.File, data []byte) error {
	gz := gzipWriterFactory(f)
	if _, err := gz.Write(data); err != nil {
		return err
	}
	return gz.Close()
}

func readGzip(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return readGzipStream(f)
}

func readGzipStream(r io.Reader) ([]byte, error) {
	gz, err := acquireGzipReader(r)
	if err != nil {
		return nil, err
	}
	defer releaseGzipReader(gz)
	return readLimitedJSON(gz)
}

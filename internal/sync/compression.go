package sync

import (
	"compress/gzip"
	"fmt"
	"io"
	"os"
)

const maxSyncJSONBytes = 8 << 20

var (
	osCreateFile      = os.Create
	gzipWriterFactory = func(f *os.File) gzipWriter { return gzip.NewWriter(f) }
)

type gzipWriter interface {
	Write(p []byte) (n int, err error)
	Close() error
}

func checkJSONSize(data []byte) error {
	if len(data) > maxSyncJSONBytes {
		return fmt.Errorf("sync JSON exceeds %d-byte limit; split the data into smaller chunks", maxSyncJSONBytes)
	}
	return nil
}

func readLimitedJSON(r io.Reader) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxSyncJSONBytes+1))
	if err != nil {
		return nil, err
	}
	if err := checkJSONSize(data); err != nil {
		return nil, err
	}
	return data, nil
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
	gz, err := gzip.NewReader(r)
	if err != nil {
		return nil, err
	}
	defer gz.Close()
	return readLimitedJSON(gz)
}

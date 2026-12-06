package registrytest

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/rand"
	"time"
)

// randomLayer создаёт несжатый tar-слой с одним файлом случайного содержимого.
func randomLayer(name string, size int) []byte {
	data := make([]byte, size)
	_, _ = rand.Read(data)
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	_ = tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(size), ModTime: time.Unix(0, 0), Typeflag: tar.TypeReg})
	_, _ = tw.Write(data)
	_ = tw.Close()
	return buf.Bytes()
}

func gzipBytes(b []byte) []byte {
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	_, _ = zw.Write(b)
	_ = zw.Close()
	return buf.Bytes()
}

// RandomLayer — экспортируемая версия для тестов других пакетов.
func RandomLayer(name string, size int) []byte { return randomLayer(name, size) }

// Gzip — экспортируемая версия для тестов других пакетов.
func Gzip(b []byte) []byte { return gzipBytes(b) }

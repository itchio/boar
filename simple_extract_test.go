package boar_test

import (
	"archive/zip"
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/itchio/boar"
	"github.com/itchio/headway/state"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type closeCounter struct {
	*os.File
	closed int
}

func (f *closeCounter) Close() error {
	f.closed++
	return f.File.Close()
}

func writeZip(t *testing.T) string {
	path := filepath.Join(t.TempDir(), "a.zip")
	out, err := os.Create(path)
	require.NoError(t, err)
	zw := zip.NewWriter(out)
	w, err := zw.Create("hello.txt")
	require.NoError(t, err)
	_, err = w.Write([]byte("hi"))
	require.NoError(t, err)
	require.NoError(t, zw.Close())
	require.NoError(t, out.Close())
	return path
}

func TestSimpleExtractArchiveFile(t *testing.T) {
	osf, err := os.Open(writeZip(t))
	require.NoError(t, err)
	f := &closeCounter{File: osf}
	defer f.File.Close()

	dest := t.TempDir()
	_, err = boar.SimpleExtract(context.Background(), &boar.SimpleExtractParams{
		ArchiveFile:       f,
		DestinationFolder: dest,
	})
	require.NoError(t, err)
	assert.Equal(t, 0, f.closed, "SimpleExtract must not close a caller's file")

	data, err := os.ReadFile(filepath.Join(dest, "hello.txt"))
	require.NoError(t, err)
	assert.Equal(t, "hi", string(data))
}

func TestSimpleExtractArchivePath(t *testing.T) {
	dest := t.TempDir()
	_, err := boar.SimpleExtract(context.Background(), &boar.SimpleExtractParams{
		ArchivePath:       writeZip(t),
		DestinationFolder: dest,
	})
	require.NoError(t, err)
	_, err = os.Stat(filepath.Join(dest, "hello.txt"))
	assert.NoError(t, err)
}

func TestSimpleExtractNeedsExactlyOneArchive(t *testing.T) {
	_, err := boar.SimpleExtract(context.Background(), &boar.SimpleExtractParams{DestinationFolder: t.TempDir()})
	assert.Error(t, err)

	osf, err := os.Open(writeZip(t))
	require.NoError(t, err)
	defer osf.Close()
	_, err = boar.SimpleExtract(context.Background(), &boar.SimpleExtractParams{
		ArchivePath:       "x.zip",
		ArchiveFile:       osf,
		DestinationFolder: t.TempDir(),
	})
	assert.Error(t, err)
}

func TestSimpleExtractUnrecognizedFile(t *testing.T) {
	dir := t.TempDir()
	notArchive := filepath.Join(dir, "notes.txt")
	require.NoError(t, os.WriteFile(notArchive, []byte("just some text, not an archive\n"), 0o644))

	_, err := boar.SimpleExtract(context.Background(), &boar.SimpleExtractParams{
		ArchivePath:       notArchive,
		DestinationFolder: filepath.Join(dir, "out"),
		Consumer:          &state.Consumer{},
	})
	assert.ErrorContains(t, err, "not a recognized archive")
}

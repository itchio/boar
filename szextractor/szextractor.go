package szextractor

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/itchio/boar/notifycloser"
	"github.com/itchio/headway/state"
	"github.com/itchio/headway/united"
	"github.com/itchio/httpkit/eos"
	"github.com/itchio/savior"
	"github.com/itchio/sevenzip-go/sz"
	"github.com/pkg/errors"
)

var dontEnsureDeps = os.Getenv("BUTLER_NO_DEPS") == "1"

// SetEnsureDeps(false) makes GetLib load whatever libraries sit next to
// the binary without checking or fetching them, for callers that run
// InstallDeps at deploy time. Equivalent to BUTLER_NO_DEPS=1.
func SetEnsureDeps(enabled bool) {
	dontEnsureDeps = !enabled
}

var ensuredDeps = false
var depChannelOverride string

// SetDepChannel overrides the default dependency channel. When set to e.g.
// "head", deps are fetched from the "{os}-{arch}-head" broth channel,
// bypassing hash verification from the hardcoded formulas.
func SetDepChannel(channel string) {
	depChannelOverride = channel
}

type SzExtractor interface {
	savior.Extractor
	GetFormat() string
	Free()
}

type szExtractor struct {
	file eos.File

	consumer     *state.Consumer
	saveConsumer savior.SaveConsumer

	archive *sz.Archive
	in      *sz.InStream
	format  string

	initialProgress float64
	progress        float64

	freed bool
}

type attempt struct {
	signature bool
	ext       string
}

func (a attempt) String() string {
	if a.signature {
		return "signature"
	} else {
		return fmt.Sprintf(".%s", a.ext)
	}
}

var _ SzExtractor = (*szExtractor)(nil)

func New(file eos.File, consumer *state.Consumer) (SzExtractor, error) {
	se := &szExtractor{
		file:         file,
		consumer:     consumer,
		saveConsumer: savior.NopSaveConsumer(),
	}
	runtime.SetFinalizer(se, func(se *szExtractor) {
		se.free()
	})

	lib, err := GetLib(consumer)
	if err != nil {
		return nil, errors.Wrap(err, "opening 7-zip library")
	}

	stats, err := file.Stat()
	if err != nil {
		return nil, errors.Wrap(err, "stat'ing file")
	}

	in, err := sz.NewInStream(file, "", stats.Size())
	if err != nil {
		return nil, errors.Wrap(err, "creating 7-zip input stream")
	}
	se.in = in

	ext := nameToExt(stats.Name())

	var attempts []attempt
	if ext != "" {
		attempts = append(attempts, attempt{ext: ext})
	}
	attempts = append(attempts, attempt{signature: true})

	switch ext {
	case "exe":
		// some self-extracting installers only work when we set the format explicitly
		attempts = append(attempts, attempt{ext: "cab"})
		attempts = append(attempts, attempt{ext: "nsis"})
	case "":
		// .exe and .dmg won't work by signature, so we have to try them explicitly
		attempts = append(attempts, attempt{ext: "exe"})
		attempts = append(attempts, attempt{ext: "cab"})
		attempts = append(attempts, attempt{ext: "dmg"})
	}

	// An archive with encrypted headers cannot be opened at all without
	// the password. Callers tell an encrypted archive from an unreadable
	// one by sz.ErrNeedPassword, so it has to survive the attempt loop.
	needPassword := false
	for _, attempt := range attempts {
		_, err = in.Seek(0, io.SeekStart)
		if err != nil {
			in.Free()
			return nil, errors.WithMessage(err, "while seeking to beginning to open with 7-zip")
		}

		in.SetExt(attempt.ext)

		archive, err := lib.OpenArchive(in, attempt.signature)
		if err == nil {
			se.archive = archive
			break
		}
		if errors.Is(err, sz.ErrNeedPassword) {
			needPassword = true
		}
	}

	if se.archive == nil {
		if se.in != nil {
			se.in.Free()
			se.in = nil
		}
		if needPassword {
			return nil, errors.WithMessagef(sz.ErrNeedPassword, "could not open with 7-zip, tried %v", attempts)
		}
		return nil, errors.Errorf("could not open with 7-zip, tried %v", attempts)
	}

	se.format = strings.ToLower(se.archive.GetArchiveFormat())
	return se, nil
}

func (se *szExtractor) GetFormat() string {
	return se.format
}

func (se *szExtractor) SetConsumer(consumer *state.Consumer) {
	se.consumer = consumer
}

func (se *szExtractor) SetSaveConsumer(saveConsumer savior.SaveConsumer) {
	se.saveConsumer = saveConsumer
}

func (se *szExtractor) Entries() []*savior.Entry {
	if se.freed {
		return nil
	}

	var entries []*savior.Entry

	numEntries, err := se.archive.GetItemCount()
	if err != nil {
		return nil
	}

	for i := range numEntries {
		item := se.archive.GetItem(int64(i))
		if entry := szEntry(item); entry != nil {
			entries = append(entries, entry)
		}
		item.Free()
	}
	return entries
}

func (se *szExtractor) Resume(checkpoint *savior.ExtractorCheckpoint, sink savior.Sink) (*savior.ExtractorResult, error) {
	if se.freed {
		return nil, errors.New("cannot use freed szExtractor")
	}

	isFresh := false

	if checkpoint == nil {
		isFresh = true
		se.consumer.Infof("→ Starting fresh extraction")
		checkpoint = &savior.ExtractorCheckpoint{
			EntryIndex: 0,
		}
	} else {
		se.consumer.Infof("↻ Resuming @ %.1f%%", checkpoint.Progress*100)
		se.initialProgress = checkpoint.Progress
	}

	numEntries, err := se.archive.GetItemCount()
	if err != nil {
		return nil, errors.Wrap(err, "getting item count")
	}

	var totalBytes int64
	var indices []int64
	// No password is ever handed to 7-zip, and libc7zip declines its
	// request mid-extraction, which 7-zip then reports as an unsupported
	// method. The item property says what is really going on.
	encryptedEntry := ""
	prepareItem := func(i int64) {
		item := se.archive.GetItem(int64(i))
		defer item.Free()
		entry := szEntry(item)
		if entry == nil {
			return
		}
		totalBytes += entry.UncompressedSize

		if int64(i) >= checkpoint.EntryIndex {
			indices = append(indices, int64(i))
			if encrypted, _ := item.GetBoolProperty(sz.PidEncrypted); encrypted && entry.Kind == savior.EntryKindFile && encryptedEntry == "" {
				encryptedEntry = entry.CanonicalPath
			}
		}
	}

	for i := range numEntries {
		prepareItem(i)
	}
	if encryptedEntry != "" {
		return nil, errors.WithMessagef(sz.ErrNeedPassword, "entry %s is encrypted", encryptedEntry)
	}

	if len(indices) > 0 {
		if isFresh {
			se.consumer.Infof("⇓ Pre-allocating %s on disk", united.FormatBytes(totalBytes))
			preallocateItem := func(i int64) error {
				item := se.archive.GetItem(int64(i))
				defer item.Free()
				entry := szEntry(item)

				if entry != nil && entry.Kind == savior.EntryKindFile {
					err = sink.Preallocate(entry)
					if err != nil {
						return errors.Wrap(err, "preallocating entries")
					}
				}
				return nil
			}

			preallocateStart := time.Now()
			for i := range numEntries {
				err = preallocateItem(i)
				if err != nil {
					return nil, errors.Wrapf(err, "preallocating item %d", i)
				}
			}
			preallocateDuration := time.Since(preallocateStart)
			se.consumer.Infof("⇒ Pre-allocated in %s, nothing can stop us now", preallocateDuration)
		}

		sc := &szCallbacks{
			se:   se,
			sink: sink,
		}
		ec, err := sz.NewExtractCallback(sc)
		if err != nil {
			return nil, errors.Wrap(err, "creating extract callback")
		}
		defer ec.Free()

		err = se.archive.ExtractSeveral(indices, ec)
		if err != nil {
			return nil, errors.Wrap(err, "extracting several files")
		}

		// a save-consumer stop is normal control flow, so it takes precedence
		// over any per-entry errors 7-zip collected in the callback
		if sc.stopped {
			return nil, savior.ErrStop
		}

		if entryErrs := ec.Errors(); len(entryErrs) > 0 {
			return nil, errors.Wrapf(entryErrs[0], "7-zip reported %d entry error(s) during extraction", len(entryErrs))
		}
	} else {
		se.consumer.Infof("Nothing to do! (all items extracted)")
	}

	// compile list of entries
	res := &savior.ExtractorResult{
		Entries: []*savior.Entry{},
	}
	listEntry := func(i int64) {
		item := se.archive.GetItem(i)
		defer item.Free()
		if entry := szEntry(item); entry != nil {
			res.Entries = append(res.Entries, entry)
		}
	}
	for i := range numEntries {
		listEntry(i)
	}

	se.free()

	return res, nil
}

func (se *szExtractor) Features() savior.ExtractorFeatures {
	return FeaturesByFormat(se.format)
}

// implement sz.ExtractCallbackFuncs

type szCallbacks struct {
	se      *szExtractor
	sink    savior.Sink
	stopped bool
}

var _ sz.ExtractCallbackFuncs = (*szCallbacks)(nil)

func (sc *szCallbacks) SetProgress(complete int64, total int64) {
	if sc.stopped {
		return
	}

	se := sc.se

	if total > 0 {
		thisRunProgress := float64(complete) / float64(total)
		actualProgress := se.initialProgress + (1.0-se.initialProgress)*thisRunProgress
		se.progress = actualProgress
		se.consumer.Progress(actualProgress)
	}
	// TODO: some formats don't have 'total' value, should we do
	// something smart there?
}

func (sc *szCallbacks) GetStream(item *sz.Item) (*sz.OutStream, error) {
	if sc.stopped {
		return nil, nil
	}

	se := sc.se

	entry := szEntry(item)
	if entry == nil {
		// skipped entry (alternate stream), don't give a stream
		return nil, nil
	}
	entryIndex := item.GetArchiveIndex()

	if entry.Kind == savior.EntryKindDir {
		err := sc.sink.Mkdir(entry)
		if err != nil {
			return nil, errors.Wrap(err, "creating directory")
		}

		// don't give a stream for a dir
		return nil, nil
	}

	if entry.Kind == savior.EntryKindSymlink {
		if entry.Linkname != "" {
			// cool, it was in the metadata, let's just do it now
			err := sc.sink.Symlink(entry, entry.Linkname)
			if err != nil {
				return nil, errors.Wrap(err, "creating symbolic link (metadata)")
			}

			// and not give a stream to 7-zip
			return nil, nil
		}

		// so we have a symlink and the linkname is in the content.
		// let's extract to an in-memory buffer and symlink on close
		buf := new(bytes.Buffer)
		nc := &notifycloser.NotifyCloser{
			Writer: buf,
			OnClose: func(totalBytes int64) error {
				err := sc.sink.Symlink(entry, buf.String())
				if err != nil {
					return errors.Wrap(err, "creating symbolic link (contents)")
				}

				return nil
			},
		}
		// give the in-memory writer to 7-zip
		return sz.NewOutStream(nc)
	}

	// if we reached this point, it's a regular file
	writer, err := sc.sink.GetWriter(entry)
	if err != nil {
		return nil, errors.Wrap(err, "getting writer for regular file")
	}

	nc := &notifycloser.NotifyCloser{
		Writer: writer,
		OnClose: func(totalBytes int64) error {
			if se.saveConsumer.ShouldSave(totalBytes) {
				checkpoint := &savior.ExtractorCheckpoint{
					EntryIndex: entryIndex + 1,
					Progress:   se.progress,
				}
				action, err := se.saveConsumer.Save(checkpoint)
				if err != nil {
					se.consumer.Warnf("7-zip extractor could not save checkpoint: %s", err.Error())
				}

				if action == savior.AfterSaveStop {
					// keep giving nil streams to 7-zip after this
					sc.stopped = true
				}
			}

			return nil
		},
	}

	return sz.NewOutStream(nc)
}

// internal methods

// Free releases the 7-zip archive and stream. Resume does this itself
// once it finishes; call Free for an extractor that won't be resumed.
// It is safe to call more than once.
func (se *szExtractor) Free() {
	se.free()
}

func (se *szExtractor) free() {
	if se.freed {
		return
	}

	if se.archive != nil {
		se.archive.Close()
		se.archive.Free()
		se.archive = nil
	}

	if se.in != nil {
		se.in.Free()
		se.in = nil
	}

	se.freed = true
}

func nameToExt(name string) string {
	ext := strings.ToLower(filepath.Ext(name))
	if ext != "" {
		ext = ext[1:] // strip "."
	}
	return ext
}

type entryKind int

const (
	// those are reverse-engineered from printing out
	// the 'attrib' param of entries in .zip and .7z files
	entryKindDir     entryKind = 0x4
	entryKindFile    entryKind = 0x8
	entryKindSymlink entryKind = 0xa
)

const (
	luckyMode = 0777
	modeMask  = 0644
)

// szEntry converts a 7-zip item to a savior entry. Returns nil for items
// that should be skipped entirely: alternate streams (HFS+/APFS extended
// attributes, NTFS ADS) which 7-zip exposes as "path:name" entries.
func szEntry(item *sz.Item) *savior.Entry {
	if isAltStream, _ := item.GetBoolProperty(sz.PidIsAltStream); isAltStream {
		return nil
	}

	var kind = entryKindFile
	var mode os.FileMode = 0644

	if attr, ok := item.GetUInt64Property(sz.PidPosixAttrib); ok {
		var kindmask uint64 = 0x0000f000
		var modemask uint64 = 0x000001ff
		kind = entryKind((attr & kindmask) >> (3 * 4))
		mode = os.FileMode(attr&modemask) & luckyMode
	}

	if attr, ok := item.GetUInt64Property(sz.PidAttrib); ok {
		var kindmask uint64 = 0xf0000000
		var modemask uint64 = 0x01ff0000
		kind = entryKind((attr & kindmask) >> (7 * 4))
		mode = os.FileMode((attr&modemask)>>(4*4)) & luckyMode
	}

	if isDir, _ := item.GetBoolProperty(sz.PidIsDir); isDir {
		kind = entryKindDir
	} else if _, ok := item.GetStringProperty(sz.PidSymLink); ok {
		kind = entryKindSymlink
	}

	switch kind {
	case entryKindDir: // that's ok
	case entryKindFile: // that's ok too
	case entryKindSymlink: // that's fine
	default:
		// uh oh, default to file
		kind = entryKindFile
	}

	if kind == entryKindFile {
		mode |= modeMask
	}

	name, _ := item.GetStringProperty(sz.PidPath)
	name = sanitizePath(name)
	uncompressedSize, _ := item.GetUInt64Property(sz.PidSize)
	compressedSize, _ := item.GetUInt64Property(sz.PidPackSize)
	linkname, _ := item.GetStringProperty(sz.PidSymLink)

	entry := &savior.Entry{
		CanonicalPath:    name,
		CompressedSize:   int64(compressedSize),
		UncompressedSize: int64(uncompressedSize),
		Mode:             mode,
		Linkname:         linkname, // will only be set for .tar files
	}

	switch kind {
	case entryKindDir:
		entry.Kind = savior.EntryKindDir
	case entryKindSymlink:
		entry.Kind = savior.EntryKindSymlink
	default:
		entry.Kind = savior.EntryKindFile
	}

	return entry
}

func sanitizePath(inPath string) string {
	outPath := filepath.ToSlash(inPath)

	if runtime.GOOS == "windows" {
		// Replace illegal character for windows paths with underscores, see
		// https://msdn.microsoft.com/en-us/library/windows/desktop/aa365247(v=vs.85).aspx
		// (N.B: that's what the 7-zip CLI seems to do)
		for i := byte(0); i <= 31; i++ {
			outPath = strings.Replace(outPath, string([]byte{i}), "_", -1)
		}
	}

	return outPath
}

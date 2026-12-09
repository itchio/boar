package boar

import (
	"context"
	"github.com/itchio/headway/state"
	"github.com/itchio/httpkit/eos"
	"github.com/itchio/httpkit/eos/option"
	"github.com/itchio/savior"
	"github.com/pkg/errors"
)

type SimpleExtractParams struct {
	// Exactly one of ArchivePath and ArchiveFile must be set.
	// ArchivePath is opened with eos.Open and closed when done.
	ArchivePath string
	// ArchiveFile is an already-open archive; the caller keeps ownership
	// and closes it.
	ArchiveFile eos.File

	DestinationFolder string
	Consumer          *state.Consumer
}

func SimpleExtract(ctx context.Context, params *SimpleExtractParams) (*savior.ExtractorResult, error) {
	if (params.ArchivePath == "") == (params.ArchiveFile == nil) {
		return nil, errors.New("SimpleExtract: exactly one of ArchivePath and ArchiveFile must be set")
	}

	f := params.ArchiveFile
	if f == nil {
		var err error
		f, err = eos.Open(ctx, params.ArchivePath, option.WithConsumer(params.Consumer))
		if err != nil {
			return nil, errors.WithStack(err)
		}
		defer f.Close()
	}

	ai, err := Probe(ProbeParams{
		Consumer: params.Consumer,
		File:     f,
	})
	if err != nil {
		return nil, errors.WithStack(err)
	}
	if ai == nil {
		return nil, errors.New("SimpleExtract: not a recognized archive format")
	}

	ex, err := ai.GetExtractor(f, params.Consumer)
	if err != nil {
		return nil, errors.WithStack(err)
	}
	defer freeExtractor(ex)
	ex.SetConsumer(params.Consumer)

	sink := &savior.FolderSink{
		Directory: params.DestinationFolder,
		Consumer:  params.Consumer,
	}
	defer sink.Close()

	res, err := ex.Resume(nil, sink)
	if err != nil {
		return nil, errors.WithStack(err)
	}

	return res, nil
}

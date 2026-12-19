package formats

import (
	"archive/zip"
	"io"
	"os"

	"github.com/adjust/rmq/v5"
	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/dataimporter/datasets"
)

type Format interface {
	ParseFile(io.Reader) error
	Import(datasets.DataSet, *ctdf.DataSourceReference) (datasets.DataImportReport, error)
}

type RealtimeQueueFormat interface {
	Format
	SetupRealtimeQueue(rmq.Queue)
}

// APIFormat imports directly from a remote API instead of a downloaded file.
// It is still a normal registered dataset and follows the same reporting and
// batch-runner lifecycle as file-backed formats.
type APIFormat interface {
	Format
	ImportAPI(datasets.DataSet, *ctdf.DataSourceReference) (datasets.DataImportReport, error)
}

// ArchiveFormat consumes a complete archive as one dataset. It is used when
// records in different members refer to each other and cannot be imported as
// independent files.
type ArchiveFormat interface {
	Format
	ParseArchive(io.ReaderAt, int64) error
}

// ReadZIP reuses a downloaded file directly. Only nested streams need spooling.
func ReadZIP(r io.Reader, read func(*zip.Reader) error) error {
	f, ok := r.(*os.File)
	if !ok {
		tmp, err := os.CreateTemp("", "travigo-import-*.zip")
		if err != nil {
			return err
		}
		defer os.Remove(tmp.Name())
		defer tmp.Close()
		if _, err = io.Copy(tmp, r); err != nil {
			return err
		}
		f = tmp
	}
	info, err := f.Stat()
	if err != nil {
		return err
	}
	archive, err := zip.NewReader(f, info.Size())
	if err != nil {
		return err
	}
	return read(archive)
}

package task

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/evergreen-ci/evergreen"
	"github.com/evergreen-ci/pail"
	"github.com/pkg/errors"
)

// generatedJSONS3Storage accesses generated JSON files stored in S3.
type generatedJSONS3Storage struct {
	bucket pail.Bucket
}

// newGeneratedJSONS3Storage sets up access to generated JSON files stored in S3.
func newGeneratedJSONS3Storage(ctx context.Context, ppConf evergreen.ParserProjectS3Config) (*generatedJSONS3Storage, error) {
	b, err := pail.NewS3MultiPartBucket(ctx, pail.S3Options{
		Name:   ppConf.Bucket,
		Prefix: ppConf.GeneratedJSONPrefix,
		Region: evergreen.DefaultEC2Region,
	})
	if err != nil {
		return nil, errors.Wrap(err, "setting up S3 multipart bucket")
	}
	return &generatedJSONS3Storage{bucket: b}, nil
}

// Find finds the generated JSON files from S3 for the given task.
func (s *generatedJSONS3Storage) Find(ctx context.Context, t *Task) (GeneratedJSONFiles, error) {
	// pail's List normalizes the prefix with filepath.Join, which drops any
	// trailing slash, so S3 lists the bare task ID prefix and can return files
	// for other tasks whose IDs share this prefix. The exact-prefix filter
	// below is what restricts results to this task's own files.
	listPrefix := t.Id + "/"
	it, err := s.bucket.List(ctx, t.Id)
	if err != nil {
		return nil, errors.Wrapf(err, "getting generated JSON files for task '%s'", t.Id)
	}

	var files GeneratedJSONFiles
	for it.Next(ctx) {
		item := it.Item()
		if !strings.HasPrefix(item.Name(), listPrefix) {
			continue
		}
		file, err := s.downloadFile(ctx, item)
		if err != nil {
			return nil, errors.Wrapf(err, "downloading file for task '%s'", t.Id)
		}
		files = append(files, file)
	}
	if err := it.Err(); err != nil {
		return nil, errors.Wrapf(err, "downloading generated JSON files from S3")
	}

	return files, nil
}

func (s *generatedJSONS3Storage) downloadFile(ctx context.Context, item pail.BucketItem) (string, error) {
	r, err := item.Get(ctx)
	if err != nil {
		return "", errors.Wrapf(err, "downloading generated JSON file '%s'", item.Name())
	}
	defer r.Close()

	b, err := io.ReadAll(r)
	if err != nil {
		return "", errors.Wrapf(err, "reading generated JSON file '%s'", item.Name())
	}

	return string(b), nil
}

// Insert inserts all the generated JSON files for the given task and sets the
// task's generated JSON storage method to S3. If the files are already
// persisted, this will no-op.
func (s *generatedJSONS3Storage) Insert(ctx context.Context, t *Task, files GeneratedJSONFiles) error {
	if t.GeneratedJSONStorageMethod != "" {
		return nil
	}

	for idx, file := range files {
		r := bytes.NewBufferString(file)

		if err := s.bucket.Put(ctx, s.bucket.Join(t.Id, fmt.Sprint(idx)), r); err != nil {
			return errors.Wrapf(err, "inserting generated JSON file #%d for task '%s'", idx, t.Id)
		}
	}

	if err := t.SetGeneratedJSONStorageMethod(ctx, evergreen.ProjectStorageMethodS3); err != nil {
		return errors.Wrapf(err, "settings generated JSON storage method to S3 for task '%s'", t.Id)
	}

	return nil
}

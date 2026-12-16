package snapshot

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	taskid "github.com/hejw/basalt/internal/core/id"
	"github.com/hejw/basalt/internal/core/safefs"
	"github.com/hejw/basalt/internal/workspace"
)

type objectClient interface {
	PutObject(context.Context, *s3.PutObjectInput, ...func(*s3.Options)) (*s3.PutObjectOutput, error)
	GetObject(context.Context, *s3.GetObjectInput, ...func(*s3.Options)) (*s3.GetObjectOutput, error)
	DeleteObject(context.Context, *s3.DeleteObjectInput, ...func(*s3.Options)) (*s3.DeleteObjectOutput, error)
}

type s3Store struct {
	client         objectClient
	bucket, prefix string
	customEndpoint bool
}

func (s s3Store) Under(rel string) (Backend, error) {
	if !validNamespace(rel) {
		return nil, errors.New("invalid storage namespace")
	}
	s.prefix = path.Join(s.prefix, rel)
	return s, nil
}

func (s s3Store) Upload(ctx context.Context, id string, f *os.File) error {
	name, err := archiveName(id)
	if err != nil {
		return err
	}
	_, err = s.client.PutObject(ctx, &s3.PutObjectInput{Bucket: &s.bucket, Key: aws.String(path.Join(s.prefix, name)), Body: f})
	return err
}

func (s s3Store) Download(ctx context.Context, id string) (io.ReadCloser, error) {
	name, err := archiveName(id)
	if err != nil {
		return nil, err
	}
	out, err := s.client.GetObject(ctx, &s3.GetObjectInput{Bucket: &s.bucket, Key: aws.String(path.Join(s.prefix, name))})
	if err != nil {
		return nil, fmt.Errorf("download S3 snapshot: %w", err)
	}
	return out.Body, nil
}

func (s s3Store) DiscardRevision(ctx context.Context, id string) error {
	name, err := archiveName(id)
	if err != nil {
		return err
	}
	_, err = s.client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: &s.bucket, Key: aws.String(path.Join(s.prefix, name))})
	return err
}

func (s s3Store) Head(ctx context.Context) (workspace.Head, error) {
	obj, e := s.client.GetObject(ctx, &s3.GetObjectInput{Bucket: &s.bucket, Key: aws.String(path.Join(s.prefix, "HEAD"))})
	if httpStatus(e) == http.StatusNotFound {
		return workspace.Head{}, nil
	}
	if e != nil {
		return workspace.Head{}, e
	}
	defer obj.Body.Close()
	etag := aws.ToString(obj.ETag)
	if etag == "" {
		return workspace.Head{}, errors.New("S3 workspace HEAD lacks an ETag")
	}
	data, err := safefs.ReadLimited(obj.Body, 64)
	if err != nil {
		return workspace.Head{}, err
	}
	return parseHead(data, etag)
}

func (s s3Store) Advance(ctx context.Context, before workspace.Head, revision string) (bool, error) {
	if !taskid.Valid(revision) {
		return false, errors.New("invalid workspace revision")
	}
	in := &s3.PutObjectInput{Bucket: &s.bucket, Key: aws.String(path.Join(s.prefix, "HEAD")), Body: strings.NewReader(revision)}
	if before.Revision == "" {
		in.IfNoneMatch = aws.String("*")
	} else {
		in.IfMatch = &before.ETag
	}
	// A retry after losing the success response could see 412 for our own
	// commit. Only one attempt can definitively identify a losing candidate.
	_, err := s.client.PutObject(ctx, in, func(o *s3.Options) { o.Retryer = aws.NopRetryer{} })
	if httpStatus(err) == http.StatusPreconditionFailed || httpStatus(err) == http.StatusConflict {
		return false, nil
	}
	return err == nil, err
}

// Some S3-compatible endpoints accept but ignore conditional headers. Exercise
// both comparisons against a dedicated object before attaching a writable session.
func (s s3Store) CheckConditions(ctx context.Context) error {
	if !s.customEndpoint {
		return nil
	}
	client := s.client
	key := aws.String(path.Join(s.prefix, "conditional-write-check"))
	put := func(match, absent *string) error {
		_, err := client.PutObject(ctx, &s3.PutObjectInput{Bucket: &s.bucket, Key: key, Body: strings.NewReader("probe-v1"), IfMatch: match, IfNoneMatch: absent})
		return err
	}
	if err := put(nil, nil); err != nil {
		return err
	}
	for _, test := range []struct{ match, absent *string }{{aws.String("\"invalid-workspace-etag\""), nil}, {nil, aws.String("*")}} {
		err := put(test.match, test.absent)
		if httpStatus(err) != http.StatusPreconditionFailed {
			if err != nil {
				return fmt.Errorf("S3 workspace requires conditional writes: %w", err)
			}
			return errors.New("S3 endpoint ignored a conditional write; shared workspaces require If-Match and If-None-Match")
		}
	}
	return nil
}

func httpStatus(err error) int {
	var response interface{ HTTPStatusCode() int }
	if errors.As(err, &response) {
		return response.HTTPStatusCode()
	}
	return 0
}

package snapshot

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	taskid "github.com/hejw/basalt/internal/core/id"
	"github.com/hejw/basalt/internal/core/safefs"
	"github.com/hejw/basalt/internal/workspace"
	"golang.org/x/sys/unix"
)

type Profile struct {
	Directory string `json:"directory,omitempty"`
	Endpoint  string `json:"endpoint,omitempty"`
	Bucket    string `json:"bucket,omitempty"`
	Region    string `json:"region,omitempty"`
	Prefix    string `json:"prefix,omitempty"`
}

func (p Profile) Validate() error {
	if p.Directory != "" {
		if !filepath.IsAbs(p.Directory) || p.Bucket != "" || p.Endpoint != "" || p.Region != "" || p.Prefix != "" {
			return errors.New("directory profile requires an absolute directory only")
		}
		return nil
	}
	if p.Bucket == "" || p.Region == "" {
		return errors.New("S3 profile requires a bucket and region")
	}
	if p.Endpoint != "" {
		u, err := url.Parse(p.Endpoint)
		if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			return errors.New("invalid S3 endpoint")
		}
		if u.Scheme != "https" && !(u.Scheme == "http" && (u.Hostname() == "127.0.0.1" || u.Hostname() == "localhost" || u.Hostname() == "::1")) {
			return errors.New("S3 endpoint requires HTTPS or loopback HTTP")
		}
	}
	return nil
}

type Backend interface {
	workspace.Revisions
	Under(string) (Backend, error)
	CheckConditions(context.Context) error
}

func (p Profile) Open(ctx context.Context) (Backend, error) {
	if err := p.Validate(); err != nil {
		return nil, err
	}
	if p.Directory != "" {
		return directoryStore(p.Directory), nil
	}
	cfg, err := config.LoadDefaultConfig(ctx, config.WithRegion(p.Region))
	if err != nil {
		return nil, fmt.Errorf("load S3 configuration: %w", err)
	}
	cfg.RequestChecksumCalculation = aws.RequestChecksumCalculationWhenRequired
	client := s3.NewFromConfig(cfg, func(o *s3.Options) {
		if p.Endpoint != "" {
			o.BaseEndpoint, o.UsePathStyle = aws.String(p.Endpoint), true
		}
	})
	return s3Store{client: client, bucket: p.Bucket, prefix: p.Prefix, customEndpoint: p.Endpoint != ""}, nil
}

func ForWorkspace(store Backend, r workspace.Ref) (Backend, error) {
	ns, err := r.Namespace()
	if err != nil {
		return nil, err
	}
	return store.Under(ns)
}

func archiveName(id string) (string, error) {
	if !taskid.Valid(id) {
		return "", errors.New("invalid snapshot ID")
	}
	return id + ".tar.gz", nil
}

func validNamespace(relative string) bool { return filepath.IsLocal(relative) && relative != "." }

func parseHead(data []byte, etag string) (workspace.Head, error) {
	id := string(data)
	if !taskid.Valid(id) {
		return workspace.Head{}, errors.New("invalid workspace HEAD")
	}
	return workspace.Head{Revision: id, ETag: etag}, nil
}

func httpStatus(err error) int {
	var response interface{ HTTPStatusCode() int }
	if errors.As(err, &response) {
		return response.HTTPStatusCode()
	}
	return 0
}

type directoryStore string

func (d directoryStore) Under(rel string) (Backend, error) {
	if !validNamespace(rel) {
		return nil, errors.New("invalid storage namespace")
	}
	if _, err := os.Stat(string(d)); err != nil {
		return nil, err
	}
	dir := filepath.Join(string(d), rel)
	return directoryStore(dir), os.MkdirAll(dir, 0700)
}

func (d directoryStore) CheckConditions(context.Context) error { return nil }

func (d directoryStore) Upload(_ context.Context, id string, f *os.File) error {
	name, err := archiveName(id)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(string(d), ".snapshot-")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err = io.Copy(tmp, f); err == nil {
		err = tmp.Sync()
	}
	if err = errors.Join(err, tmp.Close()); err != nil {
		return err
	}
	if err = os.Rename(tmp.Name(), filepath.Join(string(d), name)); err != nil {
		return err
	}
	parent, err := os.Open(string(d))
	if err != nil {
		return err
	}
	defer parent.Close()
	return parent.Sync()
}

func (d directoryStore) Download(_ context.Context, id string) (io.ReadCloser, error) {
	name, err := archiveName(id)
	if err != nil {
		return nil, err
	}
	return os.Open(filepath.Join(string(d), name))
}

func (d directoryStore) DiscardRevision(_ context.Context, id string) error {
	name, err := archiveName(id)
	if err != nil {
		return err
	}
	return os.Remove(filepath.Join(string(d), name))
}

func (d directoryStore) Head(_ context.Context) (workspace.Head, error) {
	data, err := os.ReadFile(filepath.Join(string(d), "HEAD"))
	if errors.Is(err, os.ErrNotExist) {
		return workspace.Head{}, nil
	}
	if err != nil {
		return workspace.Head{}, err
	}
	return parseHead(data, "")
}

func (d directoryStore) Advance(ctx context.Context, before workspace.Head, revision string) (bool, error) {
	if !taskid.Valid(revision) {
		return false, errors.New("invalid workspace revision")
	}
	lock, err := os.OpenFile(filepath.Join(string(d), "HEAD.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return false, err
	}
	defer lock.Close()
	tick := time.NewTicker(25 * time.Millisecond)
	defer tick.Stop()
	for {
		if err = unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err == nil {
			break
		}
		if !errors.Is(err, unix.EWOULDBLOCK) {
			return false, fmt.Errorf("lock workspace HEAD: %w", err)
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-tick.C:
		}
	}
	if current, err := d.Head(ctx); err != nil || current.Revision != before.Revision {
		return false, err
	}
	root, err := os.OpenRoot(string(d))
	if err != nil {
		return false, err
	}
	defer root.Close()
	err = safefs.WriteFile(root, "HEAD", []byte(revision))
	return err == nil, err
}

type objectClient interface {
	PutObject(context.Context, *s3.PutObjectInput, ...func(*s3.Options)) (*s3.PutObjectOutput, error)
	GetObject(context.Context, *s3.GetObjectInput, ...func(*s3.Options)) (*s3.GetObjectOutput, error)
	HeadObject(context.Context, *s3.HeadObjectInput, ...func(*s3.Options)) (*s3.HeadObjectOutput, error)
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
	obj, err := s.client.GetObject(ctx, &s3.GetObjectInput{Bucket: &s.bucket, Key: aws.String(path.Join(s.prefix, "HEAD"))})
	if httpStatus(err) == http.StatusNotFound {
		return workspace.Head{}, nil
	}
	if err != nil {
		return workspace.Head{}, err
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
	_, err := s.client.PutObject(ctx, in, func(o *s3.Options) { o.Retryer = aws.NopRetryer{} })
	if httpStatus(err) == http.StatusPreconditionFailed || httpStatus(err) == http.StatusConflict {
		return false, nil
	}
	return err == nil, err
}

func (s s3Store) CheckConditions(ctx context.Context) error {
	if !s.customEndpoint {
		return nil
	}
	key := aws.String(path.Join(s.prefix, "conditional-write-check"))
	put := func(match, absent *string) error {
		_, err := s.client.PutObject(ctx, &s3.PutObjectInput{Bucket: &s.bucket, Key: key, Body: strings.NewReader("probe-v1"), IfMatch: match, IfNoneMatch: absent})
		return err
	}
	if err := put(nil, nil); err != nil {
		return err
	}
	for _, tc := range []struct{ match, absent *string }{{aws.String("\"invalid-workspace-etag\""), nil}, {nil, aws.String("*")}} {
		if err := put(tc.match, tc.absent); httpStatus(err) != http.StatusPreconditionFailed {
			if err != nil {
				return fmt.Errorf("S3 workspace requires conditional writes: %w", err)
			}
			return errors.New("S3 endpoint ignored a conditional write; shared workspaces require If-Match and If-None-Match")
		}
	}
	return nil
}

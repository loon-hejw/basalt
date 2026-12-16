package snapshot

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	taskid "github.com/hejw/basalt/internal/core/id"
	"github.com/hejw/basalt/internal/workspace"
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

// Backend is an open snapshot namespace. Under shares the provider and connection pool.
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
			o.BaseEndpoint = aws.String(p.Endpoint)
			o.UsePathStyle = true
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

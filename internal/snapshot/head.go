package snapshot

import (
	"errors"

	taskid "github.com/hejw/basalt/internal/core/id"
	"github.com/hejw/basalt/internal/workspace"
)

func parseHead(data []byte, etag string) (workspace.Head, error) {
	id := string(data)
	if !taskid.Valid(id) {
		return workspace.Head{}, errors.New("invalid workspace HEAD")
	}
	return workspace.Head{Revision: id, ETag: etag}, nil
}

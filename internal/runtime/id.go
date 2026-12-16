package runtime

import "github.com/hejw/basalt/internal/core/id"

func newContainerID() (string, error) { return id.New() }

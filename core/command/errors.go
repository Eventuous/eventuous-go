// Copyright (C) Eventuous HQ OÜ. All rights reserved
// Licensed under the Apache License, Version 2.0.

package command

import (
	"errors"
	"fmt"

	eventuous "github.com/eventuous/eventuous-go/core"
)

// appendError reports a concurrency conflict on an append that expected a new
// stream as the exists error too: another command created the stream between
// load and append. The result matches both exists and the original error.
func appendError(expected eventuous.ExpectedState, exists, err error) error {
	if expected == eventuous.IsNew && errors.Is(err, eventuous.ErrOptimisticConcurrency) {
		return fmt.Errorf("%w: %w", exists, err)
	}
	return err
}

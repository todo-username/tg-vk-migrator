package vk

import (
	"context"
	"errors"
	"fmt"
	"net"
)

var (
	// ErrUploadBeforeSave means no request to create the permanent media object was made.
	ErrUploadBeforeSave = errors.New("VK upload stopped before saving media")
	// ErrDocumentTransferTimeout identifies a timeout during the preliminary HTTP transfer.
	ErrDocumentTransferTimeout = errors.New("VK preliminary document transfer timed out")
)

// Upload URLs contain credentials. Preserve cancellation and timeout without
// exposing the URL or arbitrary text returned by the transport.
func uploadTransportError(err error) error {
	switch {
	case errors.Is(err, context.Canceled):
		return context.Canceled
	case errors.Is(err, context.DeadlineExceeded):
		return context.DeadlineExceeded
	default:
		var netErr net.Error
		if errors.As(err, &netErr) && netErr.Timeout() {
			return context.DeadlineExceeded
		}
		return errors.New("VK upload transport failed")
	}
}

func beforeMediaSave(err error) error {
	return fmt.Errorf("%w: %w", ErrUploadBeforeSave, err)
}

func documentTransferError(err error) error {
	err = uploadTransportError(err)
	if errors.Is(err, context.DeadlineExceeded) {
		err = fmt.Errorf("%w: %w", ErrDocumentTransferTimeout, err)
	}
	return beforeMediaSave(err)
}

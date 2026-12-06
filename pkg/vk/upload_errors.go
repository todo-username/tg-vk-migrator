package vk

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
)

var (
	// ErrDocumentTooLarge identifies a definite HTTP 413 before docs.save.
	ErrDocumentTooLarge = errors.New("VK rejected document size (HTTP 413)")
	// ErrUploadBeforeSave means no request to create the permanent media object was made.
	ErrUploadBeforeSave = errors.New("VK upload stopped before saving media")
	// ErrDocumentTransfer identifies a preliminary document transfer eligible for fallback.
	ErrDocumentTransfer = errors.New("VK preliminary document transfer failed")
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
	var certificateErr *tls.CertificateVerificationError
	if errors.As(err, &certificateErr) {
		return beforeMediaSave(errors.New("verify VK document upload server certificate"))
	}
	err = uploadTransportError(err)
	if errors.Is(err, context.DeadlineExceeded) {
		err = fmt.Errorf("%w: %w", ErrDocumentTransferTimeout, err)
	}
	return documentTransferFailure(err)
}

func documentTransferFailure(err error) error {
	return beforeMediaSave(fmt.Errorf("%w: %w", ErrDocumentTransfer, err))
}

package vk

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
)

var (
	errVKTransport = errors.New("VK upload transport failed")
	// ErrDocumentTooLarge означает подтверждённый HTTP 413 до docs.save.
	ErrDocumentTooLarge = errors.New("VK rejected document size (HTTP 413)")
	// ErrUploadBeforeSave означает, что запрос на создание постоянного объекта ещё не отправлялся.
	ErrUploadBeforeSave = errors.New("VK upload stopped before saving media")
	// ErrDocumentTransfer обозначает сбой предварительной передачи документа, допускающий запасной способ загрузки.
	ErrDocumentTransfer = errors.New("VK preliminary document transfer failed")
	// ErrDocumentTransferTimeout обозначает превышение времени ожидания при предварительной HTTP-передаче.
	ErrDocumentTransferTimeout = errors.New("VK preliminary document transfer timed out")
)

// URL загрузки содержат секреты.
// Сохраняем признаки отмены и превышения времени ожидания без вывода URL и произвольного текста транспортной ошибки.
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

		return errVKTransport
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

package logger

import (
	"testing"
)

func TestNewLogger(t *testing.T) {
	log := NewLogger()
	if log == nil {
		t.Fatal("Expected non-nil Logger")
	}
	defer log.Sync()
}

func TestLoggerMethods(t *testing.T) {
	log := NewLogger()
	defer log.Sync()

	// Проверяем, что методы не вызывают панику
	log.Info("Test info message", "key", "value")
	log.Warn("Test warn message", "key", "value")
	log.Error("Test error message", "key", "value")
}

func TestLoggerSync(t *testing.T) {
	log := NewLogger()
	
	err := log.Sync()
	if err != nil {
		// Sync может вернуть ошибку на некоторых системах (например, /dev/stdout)
		// Это нормально, просто проверяем, что метод работает
		t.Logf("Sync returned error (may be expected): %v", err)
	}
}

func TestZapLogger(t *testing.T) {
	zl := &zapLogger{}
	if zl.logger != nil {
		t.Error("Expected nil logger before initialization")
	}
}

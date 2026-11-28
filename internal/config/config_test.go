package config

import (
	"os"
	"testing"
)

func TestLoad_MissingTelegramAPIID(t *testing.T) {
	os.Clearenv()
	os.Setenv("TELEGRAM_API_HASH", "test_hash")
	os.Setenv("TELEGRAM_SESSION_FILE", "session.json")
	os.Setenv("VK_ACCESS_TOKEN", "test_vk_token")
	os.Setenv("CHANNEL_MAPPINGS", `{"-1001234567890": 123456789}`)

	_, err := Load()
	if err == nil {
		t.Error("Expected error when TELEGRAM_API_ID is missing")
	}
}

func TestLoad_MissingTelegramSessionFile(t *testing.T) {
	os.Clearenv()
	os.Setenv("TELEGRAM_API_ID", "12345")
	os.Setenv("TELEGRAM_API_HASH", "test_hash")
	os.Setenv("VK_ACCESS_TOKEN", "test_vk_token")
	os.Setenv("CHANNEL_MAPPINGS", `{"-1001234567890": 123456789}`)

	_, err := Load()
	if err == nil {
		t.Error("Expected error when TELEGRAM_SESSION_FILE is missing")
	}
}

func TestLoad_MissingVKToken(t *testing.T) {
	os.Clearenv()
	os.Setenv("TELEGRAM_API_ID", "12345")
	os.Setenv("TELEGRAM_API_HASH", "test_hash")
	os.Setenv("TELEGRAM_SESSION_FILE", "session.json")
	os.Setenv("CHANNEL_MAPPINGS", `{"-1001234567890": 123456789}`)

	_, err := Load()
	if err == nil {
		t.Error("Expected error when VK_ACCESS_TOKEN is missing")
	}
}

func TestLoad_InvalidChannelMappings(t *testing.T) {
	os.Clearenv()
	os.Setenv("TELEGRAM_API_ID", "12345")
	os.Setenv("TELEGRAM_API_HASH", "test_hash")
	os.Setenv("TELEGRAM_SESSION_FILE", "session.json")
	os.Setenv("VK_ACCESS_TOKEN", "test_vk_token")
	os.Setenv("CHANNEL_MAPPINGS", `invalid json`)

	_, err := Load()
	if err == nil {
		t.Error("Expected error when CHANNEL_MAPPINGS is invalid JSON")
	}
}

func TestLoad_EmptyChannelMappings(t *testing.T) {
	os.Clearenv()
	os.Setenv("TELEGRAM_API_ID", "12345")
	os.Setenv("TELEGRAM_API_HASH", "test_hash")
	os.Setenv("TELEGRAM_SESSION_FILE", "session.json")
	os.Setenv("VK_ACCESS_TOKEN", "test_vk_token")
	os.Setenv("CHANNEL_MAPPINGS", `{}`)

	_, err := Load()
	if err == nil {
		t.Error("Expected error when CHANNEL_MAPPINGS is empty")
	}
}

func TestGetEnvOrDefault(t *testing.T) {
	os.Clearenv()
	
	result := getEnvOrDefault("NON_EXISTENT_KEY", "default_value")
	if result != "default_value" {
		t.Errorf("Expected 'default_value', got '%s'", result)
	}

	os.Setenv("TEST_KEY", "test_value")
	result = getEnvOrDefault("TEST_KEY", "default_value")
	if result != "test_value" {
		t.Errorf("Expected 'test_value', got '%s'", result)
	}
}

func TestGetEnvAsInt(t *testing.T) {
	os.Clearenv()
	
	result := getEnvAsInt("NON_EXISTENT_KEY", 42)
	if result != 42 {
		t.Errorf("Expected 42, got %d", result)
	}

	os.Setenv("TEST_INT", "100")
	result = getEnvAsInt("TEST_INT", 42)
	if result != 100 {
		t.Errorf("Expected 100, got %d", result)
	}

	os.Setenv("TEST_INVALID_INT", "not_a_number")
	result = getEnvAsInt("TEST_INVALID_INT", 42)
	if result != 42 {
		t.Errorf("Expected default 42 for invalid int, got %d", result)
	}
}

package domain

// PhotoFingerprint joins an exact file hash with a versioned decoded pixel hash.
type PhotoFingerprint struct {
	FileSHA256 string `json:"file_sha256"`
	RasterV1   string `json:"rgba16_sha256_v1,omitempty"`
}

// CommentPhotoReceipt records the exact upload and the available VK renditions
// before publication. AccessKey is a credential and must not be logged.
type CommentPhotoReceipt struct {
	AccessKey  string             `json:"access_key,omitempty"`
	Upload     PhotoFingerprint   `json:"upload"`
	Renditions []PhotoFingerprint `json:"renditions,omitempty"`
}

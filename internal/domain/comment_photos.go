package domain

// PhotoFingerprint joins an exact file hash with a versioned decoded pixel hash.
type PhotoFingerprint struct {
	FileSHA256 string `json:"file_sha256"`
	RasterV2   string `json:"straight_rgba16_sha256_v2,omitempty"`
}

// CommentPhotoReceipt records the exact upload and the available VK renditions
// before publication. AccessKey is a credential and must not be logged.
type CommentPhotoReceipt struct {
	AccessKey string             `json:"access_key,omitempty"`
	Upload    PhotoFingerprint   `json:"upload"`
	FullSize  []PhotoFingerprint `json:"full_size_v2,omitempty"`
}

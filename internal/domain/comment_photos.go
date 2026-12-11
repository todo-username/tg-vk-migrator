package domain

// PhotoFingerprint объединяет хеш файла и версионируемый хеш декодированных пикселей.
type PhotoFingerprint struct {
	FileSHA256 string `json:"file_sha256"`
	RasterV2   string `json:"straight_rgba16_sha256_v2,omitempty"`
}

// CommentPhotoReceipt фиксирует исходную загрузку и доступные версии фото VK до публикации.
// AccessKey даёт доступ к файлу, поэтому его нельзя писать в журнал.
type CommentPhotoReceipt struct {
	AccessKey     string             `json:"access_key,omitempty"`
	Upload        PhotoFingerprint   `json:"upload"`
	UploadWidth   int                `json:"upload_width,omitempty"`
	UploadHeight  int                `json:"upload_height,omitempty"`
	SmallFullSize []PhotoFingerprint `json:"small_full_size_v1,omitempty"`
	FullSize      []PhotoFingerprint `json:"full_size_v2,omitempty"`
	// Пустая строка означает, что эталон неприменим; nil оставляет возможность восстановить его по прежней квитанции.
	WhiteRasterV1 *string `json:"white_raster_sha256_v1,omitempty"`
}

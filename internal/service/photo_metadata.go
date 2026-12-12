package service

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
)

type photoMetadata struct {
	exif               []byte
	colorChunks        [][]byte
	progressiveSamples int64
	jpegICCColor       string
	animated           bool
	grayICC            bool
}

func readJPEGMetadata(data []byte) (photoMetadata, error) {
	return parseJPEG(data, false)
}

func parseJPEG(data []byte, checkEnd bool) (photoMetadata, error) {
	var metadata photoMetadata
	var scanned bool
	var profileParts, profileTotal int
	var profileColor string
	var seen [256]bool
	for offset := 2; offset < len(data); {
		start := offset
		for offset < len(data) && data[offset] == 0xff {
			offset++
		}

		if offset == start || offset == len(data) {
			return metadata, errors.New("invalid JPEG marker")
		}

		marker := data[offset]
		offset++

		if scanned && marker == 0xd9 {
			return metadata, nil
		}

		if offset+2 > len(data) || checkEnd && (marker < 0xc0 || marker >= 0xd0 && marker <= 0xd9) {
			return metadata, errors.New("invalid JPEG segment")
		}

		size := int(binary.BigEndian.Uint16(data[offset:]))
		if size < 2 || size > len(data)-offset {
			return metadata, errors.New("invalid JPEG segment length")
		}

		end := offset + size
		payload := data[offset+2 : end]
		switch {
		case marker == 0xda: // Начало скана JPEG.
			if profileParts != profileTotal {
				return metadata, errors.New("incomplete JPEG ICC profile")
			}
			metadata.jpegICCColor = profileColor

			if !checkEnd {
				return metadata, nil
			}

			if len(payload) < 6 || len(payload) != 4+2*int(payload[0]) {
				return metadata, errors.New("invalid JPEG scan header")
			}

			scanned = true
			next := jpegScanEnd(data, end)
			if next == end {
				return metadata, errors.New("empty JPEG scan")
			}

			end = next
		case scanned:
			// Между сканами пропускаем сегменты по длине, включая возможные FF D9 в их содержимом.
		case marker == 0xc2:
			if len(payload) < 6 || len(payload) != 6+3*int(payload[5]) {
				return metadata, errors.New("invalid progressive JPEG frame")
			}

			metadata.progressiveSamples = jpegSampleCount(payload)
		case marker == 0xe1 && bytes.HasPrefix(payload, []byte("Exif\x00\x00")):
			if metadata.exif != nil {
				return metadata, errors.New("multiple JPEG EXIF segments")
			}

			metadata.exif = payload[6:]
		case marker == 0xe2 && bytes.HasPrefix(payload, []byte("ICC_PROFILE\x00")):
			if len(payload) < 14 {
				return metadata, errors.New("truncated JPEG ICC segment")
			}

			index, total := int(payload[12]), int(payload[13])
			if index == 0 || index > total || seen[index] || profileParts != 0 && profileTotal != total {
				return metadata, errors.New("invalid JPEG ICC segment order")
			}

			if index == 1 {
				if len(payload) < 14+128 || string(payload[14+36:14+40]) != "acsp" {
					return metadata, errors.New("invalid JPEG ICC header")
				}
				profileColor = string(payload[14+16 : 14+20])
			}

			seen[index] = true
			profileParts++
			profileTotal = total
			metadata.colorChunks = append(metadata.colorChunks, data[start:end])
		}
		offset = end
	}

	if scanned {
		return metadata, errors.New("missing JPEG end marker")
	}

	return metadata, errors.New("missing JPEG image scan")
}

// Внутри скана FF 00 кодирует байт FF, а маркеры перезапуска не завершают скан.
func jpegScanEnd(data []byte, offset int) int {
	for ; offset+1 < len(data); offset++ {
		if data[offset] != 0xff {
			continue
		}

		marker := data[offset+1]
		if marker == 0xff {
			continue
		}

		if marker != 0 && (marker < 0xd0 || marker > 0xd7) {
			return offset
		}

		offset++
	}

	return len(data)
}

// jpegSampleCount ограничивает память под коэффициенты прогрессивного JPEG.
// Размеры кадра и факторы выборки уже проверены в DecodeConfig.
func jpegSampleCount(frame []byte) int64 {
	width := int(binary.BigEndian.Uint16(frame[3:5]))
	height := int(binary.BigEndian.Uint16(frame[1:3]))
	components := int(frame[5])
	maxH, maxV, blocks := 1, 1, 1
	if components > 1 {
		blocks = 0
		for i := range components {
			hv := frame[7+3*i]
			h, v := int(hv>>4), int(hv&15)
			maxH, maxV = max(maxH, h), max(maxV, v)
			blocks += h * v
		}
	}
	mcuX, mcuY := (width+8*maxH-1)/(8*maxH), (height+8*maxV-1)/(8*maxV)

	return int64(mcuX) * int64(mcuY) * int64(blocks) * 64
}

func readPNGMetadata(data []byte) (photoMetadata, error) {
	var metadata photoMetadata
	gray := data[25] == 0 || data[25] == 4 // Тип цвета IHDR уже проверен в DecodeConfig.
	seenColors := make(map[string]bool)

	for offset := 8; len(data)-offset >= 12; {
		size := uint64(binary.BigEndian.Uint32(data[offset:]))
		if size > uint64(len(data)-offset-12) {
			return metadata, errors.New("invalid PNG chunk length")
		}

		end := offset + 12 + int(size)
		name := string(data[offset+4 : offset+8])

		switch name {
		case "eXIf":
			if metadata.exif != nil {
				return metadata, errors.New("multiple PNG EXIF chunks")
			}

			metadata.exif = data[offset+8 : end-4]
		case "iCCP", "sRGB", "gAMA", "cHRM", "cICP", "mDCv", "cLLi":
			if seenColors[name] {
				return metadata, fmt.Errorf("duplicate PNG %s chunk", name)
			}
			seenColors[name] = true

			if name == "iCCP" {
				metadata.grayICC = gray
			}

			metadata.colorChunks = append(metadata.colorChunks, data[offset:end])
		case "acTL":
			metadata.animated = true
		case "IEND":
			return metadata, nil
		}

		offset = end
	}

	return metadata, errors.New("missing PNG IEND chunk")
}

func exifOrientation(tiff []byte) (int, error) {
	if tiff == nil {
		return 1, nil
	}

	if len(tiff) < 8 {
		return 0, errors.New("truncated EXIF TIFF header")
	}

	var order binary.ByteOrder
	switch string(tiff[:2]) {
	case "II":
		order = binary.LittleEndian
	case "MM":
		order = binary.BigEndian
	default:
		return 0, errors.New("invalid EXIF byte order")
	}

	offset := uint64(order.Uint32(tiff[4:8]))
	if order.Uint16(tiff[2:4]) != 42 || offset < 8 || offset+2 > uint64(len(tiff)) {
		return 0, errors.New("invalid EXIF IFD0 offset")
	}

	count := uint64(order.Uint16(tiff[offset:]))
	start := offset + 2
	if start+count*12+4 > uint64(len(tiff)) {
		return 0, errors.New("truncated EXIF IFD0")
	}

	orientation := 1
	seen := false
	for i := range count {
		entry := tiff[start+i*12:]
		if order.Uint16(entry) != 0x0112 {
			continue
		}

		orientation = int(order.Uint16(entry[8:10]))
		if seen || order.Uint16(entry[2:4]) != 3 || order.Uint32(entry[4:8]) != 1 || orientation < 1 || orientation > 8 {
			return 0, fmt.Errorf("invalid EXIF orientation %d", orientation)
		}

		seen = true
	}

	return orientation, nil
}

package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"

	"github.com/telegram-vk-migrator/internal/domain"
	"github.com/telegram-vk-migrator/pkg/telegram"
)

const (
	vkPhotoMaxSides  = 14_000
	vkPhotoMaxBytes  = 50_000_000
	vkPhotoMaxAspect = 20

	photoMaxPixels     = 55_000_000
	photoRasterBudget  = 512 << 20
	photoMaxInputBytes = 64 << 20
)

var (
	errPhotoPixelLimit = errors.New("unsafe photo dimensions")
	errInvalidPhoto    = errors.New("photo cannot be prepared for VK")
	photoDecodeSlot    = make(chan struct{}, 1)
)

func prepareUploadPhoto(ctx context.Context, file *telegram.DownloadedFile) (*telegram.DownloadedFile, error) {
	kind := vkUploadMediaType(file.Type, file.Data)
	if kind != domain.MediaTypePhoto && kind != "webp" {
		return file, nil
	}

	data, name, mime := file.Data, file.FileName, file.MimeType
	if kind == "webp" {
		if len(data) > photoMaxInputBytes {
			return nil, fmt.Errorf("%w: WebP exceeds %d input bytes", errInvalidPhoto, photoMaxInputBytes)
		}

		var err error
		data, err = webPAsPNG(ctx, data)
		if err != nil {
			return nil, fmt.Errorf("convert WebP image: %w", err)
		}
		name, mime = mediaFileName(name, ".png"), "image/png"
	}

	data, err := prepareVKPhoto(ctx, data)
	if file.Type == domain.MediaTypeDocument && kind == domain.MediaTypePhoto && errors.Is(err, errPhotoPixelLimit) {
		// Проверяем структуру документа без выделения растра.
		if bytes.HasPrefix(file.Data, []byte{0xff, 0xd8}) {
			_, err = readJPEGMetadata(file.Data)
			if err == nil && !bytes.HasSuffix(file.Data, []byte{0xff, 0xd9}) {
				err = errors.New("missing JPEG end marker")
			}
		} else {
			_, err = readPNGMetadata(file.Data)
		}

		if err == nil {
			return file, nil
		}
	}

	if err != nil {
		return nil, fmt.Errorf("%w: %w", errInvalidPhoto, err)
	}

	out := *file
	out.Data, out.FileName, out.MimeType = data, name, mime
	out.Type = domain.MediaTypePhoto

	return &out, nil
}

func prepareVKPhoto(ctx context.Context, data []byte) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	if len(data) > photoMaxInputBytes {
		return nil, fmt.Errorf("file exceeds %d input bytes", photoMaxInputBytes)
	}

	info, format, err := image.DecodeConfig(photoReader{ctx, bytes.NewReader(data)})
	if err != nil {
		return nil, fmt.Errorf("read photo header: %w", err)
	}

	w, h := info.Width, info.Height
	if w <= 0 || h <= 0 {
		return nil, fmt.Errorf("unsafe photo dimensions %dx%d (limit %d pixels)", w, h, photoMaxPixels)
	}

	if w > photoMaxPixels/h {
		return nil, fmt.Errorf("%w %dx%d (limit %d pixels)", errPhotoPixelLimit, w, h, photoMaxPixels)
	}

	if max(w, h) > vkPhotoMaxAspect*min(w, h) {
		return nil, fmt.Errorf("photo dimensions %dx%d exceed the %d:1 aspect ratio", w, h, vkPhotoMaxAspect)
	}

	var metadata photoMetadata
	switch format {
	case "jpeg":
		metadata, err = readJPEGMetadata(data)
	case "png":
		metadata, err = readPNGMetadata(data)
	default:
		return nil, fmt.Errorf("unsupported photo format %q", format)
	}

	if err != nil {
		return nil, err
	}

	normalize := w+h > vkPhotoMaxSides
	if !normalize && len(data) > vkPhotoMaxBytes {
		return nil, fmt.Errorf("file exceeds VK limit of %d bytes", vkPhotoMaxBytes)
	}

	orientation := 1
	if normalize {
		if metadata.animated {
			return nil, errors.New("resizing an animated PNG would discard its animation")
		}

		orientation, err = exifOrientation(metadata.exif)
		if err != nil {
			return nil, err
		}
	}

	targetW, targetH := w, h
	srcBytesPerPixel, dstBytesPerPixel := 4, 4
	if format == "png" && data[24] == 16 {
		srcBytesPerPixel, dstBytesPerPixel = 8, 8
	}

	sourceRaster := int64(w) * int64(h) * int64(srcBytesPerPixel)
	decodeRaster := sourceRaster + 4*metadata.progressiveSamples
	if format == "png" && data[28] == 1 { // Adam7 использует дополнительный растр прохода.
		decodeRaster += int64(w) * int64((h+1)/2) * int64(srcBytesPerPixel)
	}

	rasterBytes := decodeRaster
	if normalize {
		targetW, targetH = photoFitSize(w, h)
		targetRaster := int64(targetW) * int64(targetH) * int64(dstBytesPerPixel)
		rasterBytes = max(decodeRaster, sourceRaster+targetRaster)
	}

	if rasterBytes > photoRasterBudget {
		return nil, fmt.Errorf("photo %dx%d exceeds the %d MiB raster budget", w, h, photoRasterBudget>>20)
	}

	select {
	case photoDecodeSlot <- struct{}{}:
		defer func() { <-photoDecodeSlot }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}

	img, _, err := image.Decode(photoReader{ctx, bytes.NewReader(data)})
	if err != nil {
		return nil, fmt.Errorf("decode photo: %w", err)
	}

	if !normalize {
		return data, ctx.Err()
	}

	if _, cmyk := img.(*image.CMYK); cmyk {
		return nil, errors.New("resizing a CMYK JPEG requires a color-managed CMYK encoder")
	}

	gray := img.ColorModel() == color.GrayModel || img.ColorModel() == color.Gray16Model
	switch metadata.jpegICCColor {
	case "":
	case "RGB ":
		if gray {
			return nil, errors.New("RGB ICC profile does not match grayscale JPEG")
		}
	case "GRAY":
		if !gray {
			return nil, errors.New("grayscale ICC profile does not match JPEG samples")
		}
	default:
		return nil, fmt.Errorf("unsupported JPEG ICC color space %q", metadata.jpegICCColor)
	}

	if metadata.grayICC && !gray {
		return nil, errors.New("cannot preserve the grayscale ICC profile in the resized image")
	}

	target := photoResizeTarget(img, orientation, targetW, targetH, dstBytesPerPixel)
	if err := resizePhoto(ctx, img.(image.RGBA64Image), target, orientation); err != nil {
		return nil, err
	}

	return encodeVKPhoto(ctx, format, target, metadata.colorChunks)
}

func photoFitSize(w, h int) (int, int) {
	sum := w + h
	minSide := (vkPhotoMaxSides + vkPhotoMaxAspect) / (vkPhotoMaxAspect + 1)
	width := (w*vkPhotoMaxSides + sum/2) / sum
	width = max(minSide, min(vkPhotoMaxSides-minSide, width))

	return width, vkPhotoMaxSides - width
}

type photoRaster interface {
	image.Image
	SetRGBA64(x, y int, c color.RGBA64)
}

func photoResizeTarget(img image.Image, orientation, w, h, bytesPerPixel int) photoRaster {
	if orientation >= 5 {
		w, h = h, w
	}

	rect := image.Rect(0, 0, w, h)
	switch img.(type) {
	case *image.Gray:
		return image.NewGray(rect)
	case *image.Gray16:
		return image.NewGray16(rect)
	case *image.YCbCr, *image.RGBA:
		return image.NewRGBA(rect)
	default:
		if bytesPerPixel == 8 {
			return image.NewNRGBA64(rect)
		}

		return image.NewNRGBA(rect)
	}
}

// photoSourcePoint сопоставляет отображаемый пиксель с исходным растром, включая четыре зеркальные ориентации EXIF.
// Кодировщик записывает пиксели в порядке отображения.
func photoSourcePoint(x, y, w, h, orientation int) (int, int) {
	switch orientation {
	case 2:
		return w - 1 - x, y
	case 3:
		return w - 1 - x, h - 1 - y
	case 4:
		return x, h - 1 - y
	case 5:
		return y, x
	case 6:
		return y, h - 1 - x
	case 7:
		return w - 1 - y, h - 1 - x
	case 8:
		return w - 1 - y, x
	default:
		return x, y
	}
}

type photoSample struct {
	lo, hi int
	frac   float64
}

func photoSamples(src, dst int) []photoSample {
	samples := make([]photoSample, dst)
	for i := range samples {
		at := max(0, min(float64(src-1), (float64(i)+0.5)*float64(src)/float64(dst)-0.5))
		lo := int(at)
		samples[i] = photoSample{lo, min(lo+1, src-1), at - float64(lo)}
	}

	return samples
}

func resizePhoto(ctx context.Context, src image.RGBA64Image, dst photoRaster, orientation int) error {
	w, h := src.Bounds().Dx(), src.Bounds().Dy()
	displayW, displayH := w, h
	if orientation >= 5 {
		displayW, displayH = h, w
	}

	xs, ys := photoSamples(displayW, dst.Bounds().Dx()), photoSamples(displayH, dst.Bounds().Dy())
	at := func(x, y int) color.RGBA64 {
		x, y = photoSourcePoint(x, y, w, h, orientation)

		return src.RGBA64At(x, y)
	}
	for y, sy := range ys {
		if err := ctx.Err(); err != nil {
			return err
		}

		for x, sx := range xs {
			a, b := at(sx.lo, sy.lo), at(sx.hi, sy.lo)
			c, d := at(sx.lo, sy.hi), at(sx.hi, sy.hi)
			blend := func(p, q, r, s uint16) uint16 {
				top := float64(p)*(1-sx.frac) + float64(q)*sx.frac
				bottom := float64(r)*(1-sx.frac) + float64(s)*sx.frac

				return uint16(top*(1-sy.frac) + bottom*sy.frac + 0.5)
			}
			// RGBA64At возвращает значения с учётом альфа-канала и предотвращает цветные ореолы у прозрачных границ.
			dst.SetRGBA64(x, y, color.RGBA64{R: blend(a.R, b.R, c.R, d.R), G: blend(a.G, b.G, c.G, d.G),
				B: blend(a.B, b.B, c.B, d.B), A: blend(a.A, b.A, c.A, d.A)})
		}
	}

	return ctx.Err()
}

type photoReader struct {
	ctx context.Context
	io.Reader
}

func (r photoReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}

	return r.Reader.Read(p)
}

type photoOutput struct {
	ctx         context.Context
	data        []byte
	colorChunks [][]byte
	headerBytes int
}

func (out *photoOutput) Write(p []byte) (int, error) {
	if err := out.ctx.Err(); err != nil {
		return 0, err
	}

	n := len(p)

	if len(out.colorChunks) > 0 {
		header := min(len(p), out.headerBytes)

		out.data = append(out.data, p[:header]...)
		out.headerBytes -= header
		p = p[header:]

		if out.headerBytes == 0 {
			for _, chunk := range out.colorChunks {
				if len(chunk) > vkPhotoMaxBytes-len(out.data) {
					return 0, fmt.Errorf("encoded photo exceeds %d bytes", vkPhotoMaxBytes)
				}
				out.data = append(out.data, chunk...)
			}
			out.colorChunks = nil
		}
	}

	if len(p) > vkPhotoMaxBytes-len(out.data) {
		return 0, fmt.Errorf("encoded photo exceeds %d bytes", vkPhotoMaxBytes)
	}
	out.data = append(out.data, p...)

	return n, nil
}

func encodeVKPhoto(ctx context.Context, format string, img image.Image, colors [][]byte) ([]byte, error) {
	out := &photoOutput{ctx: ctx, colorChunks: colors, headerBytes: 2}
	var err error
	if format == "jpeg" {
		err = jpeg.Encode(out, img, &jpeg.Options{Quality: 95})
	} else {
		// Цветовые данные PNG размещаются после IHDR перед данными изображения.
		out.headerBytes = 33
		err = png.Encode(out, img)
	}

	if err != nil {
		return nil, fmt.Errorf("encode resized %s: %w", format, err)
	}

	return out.data, ctx.Err()
}

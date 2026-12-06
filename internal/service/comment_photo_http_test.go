package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/telegram-vk-migrator/internal/config"
	"github.com/telegram-vk-migrator/internal/domain"
	"github.com/telegram-vk-migrator/internal/repository"
	"github.com/telegram-vk-migrator/pkg/ratelimiter"
	"github.com/telegram-vk-migrator/pkg/telegram"
	"github.com/telegram-vk-migrator/pkg/vk"
)

type photoPublicationRepo struct {
	*MockCommentRepository
	slot     string
	receipts map[string]domain.CommentPhotoReceipt
}

func (r *photoPublicationRepo) SaveCommentPhotoUpload(_ context.Context, _ int64, slot, attachment string, receipt domain.CommentPhotoReceipt) error {
	r.slot = slot
	r.receipts[attachment] = receipt
	return nil
}

func (r *photoPublicationRepo) CommentPhotoReceipts(context.Context, int64) (map[string]domain.CommentPhotoReceipt, error) {
	return r.receipts, nil
}

func TestCommentPhotoReceiptAndPublicationRestart(t *testing.T) {
	for _, tc := range []struct {
		name, expected                                                                                             string
		legacy, sourceLookup, copyLookup, resized, smallerVariant, substituted, sameFile, sameThumbnail, normalize bool
		wide, wideDocument, missingInitialEvidence                                                                 bool
	}{
		{name: "wall CDN exact bytes", sameFile: true},
		{name: "wide JPEG photo exact VK rendition", wide: true},
		{name: "wide JPEG document exact VK rendition", wide: true, wideDocument: true},
		{name: "wide JPEG existing empty FullSizeV2", wide: true, wideDocument: true, missingInitialEvidence: true},
		{name: "wide JPEG different largest with exact smaller rendition", wide: true, wideDocument: true, substituted: true, smallerVariant: true, expected: "unverified"},
		{name: "normalized document retried and verified against upload", normalize: true},
		{name: "wall CDN exact raster"},
		{name: "individual access keys", sourceLookup: true, copyLookup: true},
		{name: "resized largest with exact smaller rendition", resized: true, smallerVariant: true, expected: "unverified"},
		{name: "resize without exact rendition", resized: true, expected: "unverified"},
		{name: "foreign image with same dimensions", substituted: true, expected: "unverified"},
		{name: "foreign image with identical thumbnail", substituted: true, sameThumbnail: true, expected: "unverified"},
		{name: "legacy source access error 200", legacy: true, expected: "unverified"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pngImage := func(width int, pixel uint8, compression png.CompressionLevel) []byte {
				t.Helper()
				img := image.NewRGBA(image.Rect(0, 0, width, 512))
				img.SetRGBA(0, 0, color.RGBA{R: pixel, A: 255})
				var out bytes.Buffer
				encoder := png.Encoder{CompressionLevel: compression}
				if err := encoder.Encode(&out, img); err != nil {
					t.Fatal(err)
				}
				return out.Bytes()
			}
			input := pngImage(1600, 90, png.BestSpeed)
			mediaType, filename := domain.MediaTypePhoto, "input.png"
			if tc.normalize {
				input = testPhotoJPEG(t, 13301, 700)
				mediaType, filename = domain.MediaTypeDocument, "input.jpg"
			}
			var submitted []byte
			transfers := 0
			reference := pngImage(1200, 40, png.NoCompression)
			width, pixel := 1200, uint8(40)
			if tc.resized {
				width = 1300
			}
			if tc.substituted {
				pixel = 50
			}
			copied := pngImage(width, pixel, png.BestCompression)
			if tc.sameFile {
				copied = reference
			} else if bytes.Equal(copied, reference) {
				t.Fatal("fixture must use different bytes")
			}
			height := 512
			var smaller []byte
			if tc.wide {
				height, width = 264, 1440
				jpegImage := func(w, h, quality int, alternate bool) []byte {
					t.Helper()
					raster := image.NewGray(image.Rect(0, 0, w, h))
					for y := range h {
						for x := range w {
							value := (x ^ y) % 256
							if alternate {
								value = 255 - value
							}
							raster.SetGray(x, y, color.Gray{Y: uint8(value)})
						}
					}
					var out bytes.Buffer
					if err := jpeg.Encode(&out, raster, &jpeg.Options{Quality: quality}); err != nil {
						t.Fatal(err)
					}
					return out.Bytes()
				}
				input = jpegImage(1440, 264, 95, false)
				reference = jpegImage(1440, 264, 50, false)
				copied = reference
				if tc.substituted {
					copied = jpegImage(1440, 264, 50, true)
				}
				if bytes.Equal(input, reference) {
					t.Fatal("VK fixture must re-encode the input JPEG")
				}
				if tc.smallerVariant {
					smaller = jpegImage(1280, 235, 50, false)
				}
				filename = "input.jpg"
				if tc.wideDocument {
					mediaType = domain.MediaTypeDocument
				}
			}
			const source = "photo7_17"
			row := &domain.Comment{ID: 1, TelegramMessageID: 55, TelegramMediaThreadID: 9, Text: "caption"}
			repo := &photoPublicationRepo{MockCommentRepository: publicationRepo(t, []*domain.Comment{row}),
				receipts: make(map[string]domain.CommentPhotoReceipt)}
			repo.LockPostFunc = func(context.Context, int64) (repository.CommentRepositoryInterface, func(), error) {
				return repo, func() {}, nil
			}
			repo.SaveAttachmentFunc = func(_ context.Context, _ int64, attachment string) error {
				row.VKAttachment = attachment
				return nil
			}
			if tc.legacy {
				row.VKAttachment = source
			}
			download := &videoCommentDownload{file: telegram.DownloadedFile{Type: mediaType, FileName: filename, Data: input}}
			uploadCount, writes, reads, denied, keyed := 0, 0, 0, 0, 0
			rendition := func(path string, width int) string {
				return fmt.Sprintf(`{"url":"https://photo.userapi.com/%s","width":%d,"height":%d}`, path, width, height)
			}
			sourceWidth := 1200
			if tc.wide {
				sourceWidth = 1440
			}
			sourceSizes := rendition("reference", sourceWidth)
			copySizes := rendition("copied", width)
			if tc.normalize {
				copySizes = `{"url":"https://photo.userapi.com/copied","width":13300,"height":700}`
			}
			if tc.sameThumbnail {
				copySizes += "," + rendition("thumbnail", 4)
				sourceSizes += "," + rendition("thumbnail", 4)
			}
			if tc.wide && tc.smallerVariant {
				// Обе записи содержат одну и ту же уменьшенную версию. Её скачивать не требуется.
				const small = `,{"url":"https://photo.userapi.com/smaller","width":1280,"height":235}`
				sourceSizes += small
				copySizes += small
			} else if tc.smallerVariant {
				// Совпадение уменьшенных копий не отменяет расхождения самых крупных версий.
				copySizes += "," + rendition("unchanged", 1200)
			}
			log := &audioUploadLog{}
			transport := http.DefaultTransport
			t.Cleanup(func() { http.DefaultTransport = transport })
			http.DefaultTransport = commentVKTransport(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Host == "photo.userapi.com" && r.Header.Get("Authorization") != "" {
					t.Fatal("credentials sent to CDN")
				}
				if strings.HasPrefix(r.URL.Path, "/method/") {
					w.Header().Set("Content-Type", "application/json")
				}
				switch r.URL.Path {
				case "/method/photos.getWallUploadServer":
					fmt.Fprint(w, `{"response":{"upload_url":"https://upload.fixture/transfer"}}`)
				case "/transfer":
					transfers++
					file, header, err := r.FormFile("photo")
					if err != nil {
						t.Fatal(err)
					}
					body, err := io.ReadAll(file)
					file.Close()
					if err != nil || header.Filename != filename {
						t.Fatalf("read photo upload: %v, filename=%q", err, header.Filename)
					}
					if tc.normalize {
						info, err := jpeg.DecodeConfig(bytes.NewReader(body))
						if err != nil || info.Width != 13300 || info.Height != 700 || bytes.Equal(body, input) {
							t.Fatalf("upload was not normalized: %dx%d, %v", info.Width, info.Height, err)
						}
						if transfers == 1 {
							submitted = body
							w.WriteHeader(http.StatusMethodNotAllowed)
							return
						}
						if !bytes.Equal(body, submitted) {
							t.Fatal("retry sent a different image")
						}
					} else {
						if !bytes.Equal(body, input) {
							t.Fatal("compatible photo bytes changed")
						}
						submitted = body
					}
					fmt.Fprint(w, `{"server":1,"photo":"receipt","hash":"fixture"}`)
				case "/method/photos.saveWallPhoto":
					uploadCount++
					sizes := sourceSizes
					if tc.sourceLookup || tc.missingInitialEvidence {
						sizes = ""
					}
					fmt.Fprintf(w, `{"response":[{"owner_id":7,"id":17,"access_key":"source_key","sizes":[%s]}]}`, sizes)
				case "/reference", "/unchanged":
					w.Write(reference)
				case "/smaller":
					t.Error("smaller rendition was fetched as evidence")
					w.Write(smaller)
				case "/thumbnail":
					w.Write(pngImage(4, 1, png.BestSpeed))
				case "/copied":
					if tc.normalize {
						w.Write(submitted)
					} else {
						w.Write(copied)
					}
				case "/method/photos.getById":
					switch r.FormValue("photos") {
					case "7_17_source_key":
						if tc.missingInitialEvidence {
							keyed++
							if writes == 0 {
								fmt.Fprint(w, `{"error":{"error_code":200,"error_msg":"private photo"}}`)
								return
							}
							fmt.Fprintf(w, `{"response":[{"owner_id":7,"id":17,"sizes":[%s]}]}`, sourceSizes)
							return
						}
						if !tc.sourceLookup || writes != 0 {
							t.Fatal("source has to be read before publication")
						}
						keyed++
						fmt.Fprintf(w, `{"response":[{"owner_id":7,"id":17,"sizes":[%s]}]}`, sourceSizes)
					case "-9_27_copy_key":
						if !tc.copyLookup && tc.expected == "" {
							t.Fatal("unnecessary published photo lookup")
						}
						keyed++
						fmt.Fprintf(w, `{"response":[{"owner_id":-9,"id":27,"sizes":[%s]}]}`, copySizes)
					case "7_17":
						if !tc.legacy {
							t.Fatal("source should use its key or saved evidence")
						}
						denied++
						fmt.Fprint(w, `{"error":{"error_code":200,"error_msg":"private photo"}}`)
					default:
						t.Fatal("published photo lookup used the wrong key or a batch")
					}
				case "/method/wall.createComment":
					writes++
					want := source
					if !tc.legacy {
						want += "_source_key"
						receipt := repo.receipts[source]
						if repo.slot != "55:0" || receipt.AccessKey != "source_key" || receipt.Upload.FileSHA256 != fmt.Sprintf("%x", sha256.Sum256(submitted)) ||
							receipt.Upload.RasterV2 == "" || (len(receipt.FullSize) == 0) != tc.missingInitialEvidence {
							t.Fatal("publication started without expected upload and VK evidence")
						}
						if len(receipt.FullSize) != 0 && (receipt.Upload.RasterV2 == receipt.FullSize[0].RasterV2 ||
							receipt.FullSize[0].FileSHA256 != fmt.Sprintf("%x", sha256.Sum256(reference))) {
							t.Fatal("publication started without persisted upload and VK evidence")
						}
					}
					if r.FormValue("attachments") != want || row.VKAttachment != source || !row.VKPublicationPending {
						t.Fatal("publication did not use the saved photo receipt")
					}
					fmt.Fprint(w, `{"response":{"comment_id":60}}`)
				case "/method/wall.getComment":
					reads++
					if r.FormValue("comment_id") != "60" || row.VKPublicationPending ||
						len(row.VKCommentIDs) != 1 || row.VKCommentIDs[0] != 60 {
						t.Fatal("verification began before the VK comment ID was saved")
					}
					sizes := copySizes
					if tc.copyLookup {
						sizes = ""
					}
					fmt.Fprintf(w, `{"response":{"items":[{"id":60,"post_id":42,"from_id":-9,"attachments":[{"type":"photo","photo":{"owner_id":-9,"id":27,"album_id":-8,"access_key":"copy_key","sizes":[%s]}}]}]}}`, sizes)
				default:
					t.Fatalf("unexpected request %s", r.URL.Path)
				}
			})
			client := vk.NewClient(vk.StaticToken("fixture"), ratelimiter.New(100), log)
			for i := 0; i < 2; i++ {
				svc := &MigrationService{tgClient: download, vkClient: client, commentRepo: repo,
					cfg: &config.Config{RetryMaxAttempts: 2}, log: log}
				err := svc.migrateComments(t.Context(), &domain.Post{ID: 2, VKGroupID: 9, VKPostID: 42}, 42, false, false)
				if tc.expected == "" && err != nil || tc.expected != "" && !errors.Is(err, vk.ErrCommentPhotoUnverified) {
					t.Fatalf("run %d: %v", i+1, err)
				}
			}
			wantUploads, wantReads := 1, 1
			if tc.legacy {
				wantUploads = 0
			}
			if tc.expected != "" {
				wantReads = 2
			}
			wantTransfers := wantUploads
			if tc.normalize {
				wantTransfers++
			}
			if transfers != wantTransfers {
				t.Fatalf("photo transfers=%d want %d", transfers, wantTransfers)
			}
			if uploadCount != wantUploads || download.calls != wantUploads || writes != 1 || reads != wantReads ||
				(row.Status == domain.StatusCompleted) != (tc.expected == "") {
				t.Fatalf("uploads=%d downloads=%d creates=%d reads=%d status=%q", uploadCount, download.calls, writes, reads, row.Status)
			}
			if tc.legacy && denied != 2 || (tc.sourceLookup || tc.missingInitialEvidence) && keyed != 2 ||
				strings.Contains(log.messages.String(), "source_key") || strings.Contains(log.messages.String(), "copy_key") {
				t.Fatal("unexpected access-key handling")
			}
		})
	}
}

package service

import (
	"bytes"
	"compress/gzip"
	"image/gif"
	"os/exec"
	"testing"
)

func TestTGSProducesAnimatedGIF(t *testing.T) {
	if _, err := exec.LookPath("lottieconverter"); err != nil {
		t.Skip("lottieconverter unavailable")
	}
	output, err := tgsAsGIF(t.Context(), tgsAnimationFixture(t))
	if err != nil {
		t.Fatal(err)
	}
	frames, err := gif.DecodeAll(bytes.NewReader(output))
	if err != nil {
		t.Fatal(err)
	}
	if len(frames.Image) < 2 {
		t.Fatalf("expected animated GIF, got %d frame(s)", len(frames.Image))
	}
	first := frames.Image[0]
	if _, _, _, alpha := first.At(0, 0).RGBA(); alpha != 0 {
		t.Fatalf("TGS background should be transparent, alpha = %d", alpha)
	}
	for _, frame := range frames.Image[1:] {
		if frame.Rect != first.Rect || !bytes.Equal(frame.Pix, first.Pix) {
			return
		}
	}
	t.Fatal("all GIF frames are identical")
}

func tgsAnimationFixture(t *testing.T) []byte {
	t.Helper()
	const animation = `{
		"v":"5.7.0","fr":30,"ip":0,"op":30,"w":64,"h":64,"assets":[],
		"layers":[{"ty":1,"ind":1,"ip":0,"op":30,"st":0,"sw":16,"sh":16,"sc":"#FF0000",
			"ks":{"o":{"a":0,"k":100},"r":{"a":0,"k":0},"a":{"a":0,"k":[0,0,0]},
				"s":{"a":0,"k":[100,100,100]},"p":{"a":1,"k":[
					{"t":0,"s":[4,16,0],"e":[40,16,0],"i":{"x":0.5,"y":0.5},"o":{"x":0.5,"y":0.5}},
					{"t":29,"s":[40,16,0]}
				]}}}]
	}`
	var data bytes.Buffer
	writer := gzip.NewWriter(&data)
	if _, err := writer.Write([]byte(animation)); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return data.Bytes()
}

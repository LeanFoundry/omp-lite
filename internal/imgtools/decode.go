package imgtools

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"image/jpeg"
	"image/png"
	"net/http"
)

var (
	pngMagic  = []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}
	jpegMagic = []byte{0xff, 0xd8, 0xff}
)

// decodeItem turns one response item into validated bytes. A present
// b64_json wins over url, matching the extension.
func decodeItem(ctx context.Context, hc *http.Client, b64JSON, url *string) (DecodedImage, error) {
	var data []byte
	if b64JSON != nil {
		decoded, err := decodeBase64Image(*b64JSON)
		if err != nil {
			return DecodedImage{}, err
		}
		data = decoded
	} else if url != nil {
		downloaded, err := downloadImage(ctx, hc, *url)
		if err != nil {
			return DecodedImage{}, err
		}
		data = downloaded
	} else {
		return DecodedImage{}, errors.New("image has neither b64_json nor url")
	}
	format, width, height, err := inspectImage(data)
	if err != nil {
		return DecodedImage{}, err
	}
	return DecodedImage{Data: data, Format: format, Width: width, Height: height}, nil
}

// decodeBase64Image performs canonical standard-base64 validation: exact
// length, alphabet and padding, plus a round-trip so the provider cannot
// smuggle a decoded blob larger than the encoded length implies.
func decodeBase64Image(encoded string) ([]byte, error) {
	if encoded == "" {
		return nil, errors.New("invalid base64 image: empty payload")
	}
	if len(encoded) > maxBase64Bytes {
		return nil, errors.New("invalid or oversized base64 image")
	}
	if len(encoded)%4 != 0 {
		return nil, errors.New("invalid base64 image: length is not a multiple of four")
	}
	for i := range len(encoded) {
		c := encoded[i]
		switch {
		case c >= 'A' && c <= 'Z', c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '+', c == '/':
		case c == '=' && i >= len(encoded)-2:
		default:
			return nil, errors.New("invalid base64 image: non-canonical character")
		}
	}
	data, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return nil, errors.New("invalid base64 image")
	}
	if base64.StdEncoding.EncodeToString(data) != encoded {
		return nil, errors.New("invalid base64 image: not canonical")
	}
	return data, nil
}

// inspectImage enforces the byte cap, magic bytes and decodes the pixel
// dimensions. WebP dimensions are parsed from the RIFF chunks because the
// standard library has no WebP decoder.
func inspectImage(data []byte) (format string, width, height int, err error) {
	if len(data) == 0 {
		return "", 0, 0, errors.New("image is empty")
	}
	if len(data) > MaxImageBytes {
		return "", 0, 0, errors.New("image exceeds 35 MiB")
	}
	switch {
	case bytes.HasPrefix(data, pngMagic):
		cfg, cfgErr := png.DecodeConfig(bytes.NewReader(data))
		if cfgErr != nil {
			return "", 0, 0, fmt.Errorf("invalid PNG image: %w", cfgErr)
		}
		return "png", cfg.Width, cfg.Height, nil
	case bytes.HasPrefix(data, jpegMagic):
		cfg, cfgErr := jpeg.DecodeConfig(bytes.NewReader(data))
		if cfgErr != nil {
			return "", 0, 0, fmt.Errorf("invalid JPEG image: %w", cfgErr)
		}
		return "jpeg", cfg.Width, cfg.Height, nil
	case len(data) >= 12 && string(data[0:4]) == "RIFF" && string(data[8:12]) == "WEBP":
		w, h, cfgErr := WebPDimensions(data)
		if cfgErr != nil {
			return "", 0, 0, cfgErr
		}
		return "webp", w, h, nil
	}
	return "", 0, 0, errors.New("expected a PNG, JPEG, or WebP image")
}

// WebPDimensions reads the canvas size for VP8X, VP8 (lossy) and VP8L
// (lossless) bitstreams. Only the header is inspected.
func WebPDimensions(data []byte) (int, int, error) {
	if len(data) < 20 {
		return 0, 0, errors.New("invalid WebP image: truncated header")
	}
	chunk := string(data[12:16])
	switch chunk {
	case "VP8X":
		if len(data) < 30 {
			return 0, 0, errors.New("invalid WebP image: truncated VP8X header")
		}
		width := 1 + int(data[24]) + int(data[25])<<8 + int(data[26])<<16
		height := 1 + int(data[27]) + int(data[28])<<8 + int(data[29])<<16
		return width, height, nil
	case "VP8 ":
		if len(data) < 30 {
			return 0, 0, errors.New("invalid WebP image: truncated VP8 header")
		}
		if data[23] != 0x9d || data[24] != 0x01 || data[25] != 0x2a {
			return 0, 0, errors.New("invalid WebP image: missing VP8 start code")
		}
		width := int(binary.LittleEndian.Uint16(data[26:28]) & 0x3fff)
		height := int(binary.LittleEndian.Uint16(data[28:30]) & 0x3fff)
		if width == 0 || height == 0 {
			return 0, 0, errors.New("invalid WebP image: zero dimensions")
		}
		return width, height, nil
	case "VP8L":
		if len(data) < 25 {
			return 0, 0, errors.New("invalid WebP image: truncated VP8L header")
		}
		if data[20] != 0x2f {
			return 0, 0, errors.New("invalid WebP image: missing VP8L signature")
		}
		b0, b1, b2, b3 := data[21], data[22], data[23], data[24]
		width := 1 + int(b0) + int(b1&0x3f)<<8
		height := 1 + int(b3&0xf)<<10 + int(b2)<<2 + int((b1&0xc0)>>6)
		return width, height, nil
	default:
		return 0, 0, fmt.Errorf("invalid WebP image: unsupported chunk %q", chunk)
	}
}

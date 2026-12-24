package anthropic

import (
	"bytes"
	"fmt"
	"image"

	_ "image/gif" // for its size
	_ "image/jpeg"
	_ "image/png"

	"github.com/OplaTech-Studio/kode/internal/llm"
)

// The limits of https://platform.claude.com/docs/en/build-with-claude/vision, in
// pixels of a side. Amazon Bedrock has the first one for all its models.
const (
	maxImageSide     = 8000
	manyImages       = 20
	maxManyImageSide = 3000 // of each image in a request with more than manyImages
)

// LeftOut tells for the images of messages, which go into one request, what the
// model reads in place of one that is above a limit, and "" for the others. It
// would fail every request for as long as it stays in the history.
func LeftOut(messages []llm.Message, maxBytes int) func(llm.Image) string {
	count := 0
	for _, m := range messages {
		count += len(m.Images)
	}
	side := maxImageSide
	if count > manyImages {
		side = maxManyImageSide
	}
	return func(img llm.Image) string {
		if len(img.Data) > maxBytes {
			return fmt.Sprintf("[an image is left out: it has %d bytes and this provider takes %d; scale it down]", len(img.Data), maxBytes)
		}
		// ponytail: the size of a WebP is not known, the standard library cannot read it
		if size, _, err := image.DecodeConfig(bytes.NewReader(img.Data)); err == nil && max(size.Width, size.Height) > side {
			return fmt.Sprintf("[an image is left out: it has %dx%d pixels and this provider takes %d on a side; scale it down or cut it]", size.Width, size.Height, side)
		}
		return ""
	}
}

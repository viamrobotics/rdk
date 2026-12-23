package rimage

import (
	"bytes"
	"encoding/binary"
	"image"
	"testing"

	"go.viam.com/test"
)

// Raw RGBA header claims a payload the body doesn't carry.
func TestRawRGBAHeaderLengthMismatch(t *testing.T) {
	var buf bytes.Buffer
	buf.Write(RGBABitmapMagicNumber)
	_ = binary.Write(&buf, binary.BigEndian, uint32(10_000))
	_ = binary.Write(&buf, binary.BigEndian, uint32(10_000))

	_, _, err := image.Decode(&buf)
	test.That(t, err, test.ShouldNotBeNil)
	test.That(t, err.Error(), test.ShouldContainSubstring, "body length mismatch")
}

// Depth header claims a huge payload with no body.
func TestViamDepthHeaderLengthMismatch(t *testing.T) {
	var buf bytes.Buffer
	buf.Write(DepthMapMagicNumber)
	_ = binary.Write(&buf, binary.BigEndian, uint64(10_000))
	_ = binary.Write(&buf, binary.BigEndian, uint64(10_000))

	_, err := ReadDepthMap(&buf)
	test.That(t, err, test.ShouldNotBeNil)
	test.That(t, err.Error(), test.ShouldContainSubstring, "body length mismatch")
}

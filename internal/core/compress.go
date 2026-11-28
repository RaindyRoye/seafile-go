package core

import (
	"bytes"
	"compress/zlib"
	"crypto/sha1"
	"encoding/hex"
	"io"
)

// Seafile stores fs objects (file and directory metadata) zlib-compressed on
// disk and on the wire, while their id is the SHA1 of the *uncompressed* JSON.
// common/fs-mgr.c does the same (seaf_compress with Z_DEFAULT_COMPRESSION),
// which is byte-for-byte what compress/zlib.NewWriter produces.
//
// Objects written before M2 were stored raw; reads accept both layouts so old
// libraries keep working.

// compressFS returns the on-disk representation of an fs object.
func compressFS(json []byte) ([]byte, error) {
	var buf bytes.Buffer
	w := zlib.NewWriter(&buf)
	if _, err := w.Write(json); err != nil {
		w.Close()
		return nil, err
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// looksZlib reports whether data starts with a zlib header (0x78 0x9c/0x01/0xda),
// i.e. whether it is a compressed fs object rather than a legacy raw one.
func looksZlib(data []byte) bool {
	if len(data) < 2 {
		return false
	}
	if data[0] != 0x78 {
		return false
	}
	// FLG: FCHECK must make (CMF<<8|FLG) a multiple of 31
	return (uint16(data[0])<<8|uint16(data[1]))%31 == 0
}

// decompressFS turns an on-disk fs object back into JSON, accepting both the
// compressed layout and the legacy raw layout.
func decompressFS(data []byte) ([]byte, error) {
	if !looksZlib(data) {
		return data, nil
	}
	r, err := zlib.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	defer r.Close()
	return io.ReadAll(r)
}

// FSObjectDigest is the SHA1 of the uncompressed object, i.e. the object id.
func FSObjectDigest(json []byte) string {
	sum := sha1.Sum(json)
	return hex.EncodeToString(sum[:])
}

// IsCompressedFS reports whether data is already in Seafile's compressed fs
// object layout.
func IsCompressedFS(data []byte) bool { return looksZlib(data) }

// CompressFSForMigrate compresses an object that may have been written raw.
func CompressFSForMigrate(plain []byte) ([]byte, error) { return compressFS(plain) }

// CompressFSForTest exposes the on-disk compression to tests in other packages.
func CompressFSForTest(json []byte) ([]byte, error) { return compressFS(json) }

// DecompressFSForTest exposes decompression to tests in other packages.
func DecompressFSForTest(data []byte) ([]byte, error) { return decompressFS(data) }

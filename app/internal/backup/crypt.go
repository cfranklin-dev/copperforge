// Package backup exports a whole Copperforge instance (database and project
// repositories) as a passphrase-encrypted .tar.gz and restores one (issue
// #124).
//
// The encrypted file is a fixed header followed by the archive in chunks
// sealed with AES-256-GCM under a key derived from the passphrase with
// scrypt. Every chunk's nonce carries its index and a final-chunk flag and
// the header is each chunk's additional data, so a wrong passphrase, an
// edited header, reordered or dropped chunks and a truncated file all fail
// authentication instead of yielding partial data.
package backup

import (
	"bufio"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"

	"golang.org/x/crypto/scrypt"
)

const (
	magic        = "CFBACKUP"
	formatV1     = 1
	saltSize     = 16
	prefixSize   = 7 // nonce = prefix(7) | chunk index(4) | final flag(1)
	headerSize   = len(magic) + 1 + 3 + saltSize + prefixSize
	chunkSize    = 64 << 10
	tagSize      = 16
	defaultLogN  = 17 // scrypt N = 2^17: 128 MiB, a fraction of a second
	maxLogN      = 20 // refuse headers that would make decryption costly
	scryptR      = 8
	scryptP      = 1
	maxChunks    = 1<<32 - 1
	finalFlag    = 1
	notFinalFlag = 0

	// MinPassphrase is the shortest passphrase Encrypt accepts.
	MinPassphrase = 12
)

// ErrDecrypt means the file is not a Copperforge backup, the passphrase is
// wrong or the file was changed or cut short. The causes cannot be told
// apart by design.
var ErrDecrypt = errors.New("wrong passphrase, or the file is not a complete Copperforge backup")

// logN is the scrypt cost used for new files; tests lower it.
var logN = defaultLogN

func deriveKey(passphrase string, salt []byte, n uint8, r, p uint8) (cipher.AEAD, error) {
	key, err := scrypt.Key([]byte(passphrase), salt, 1<<n, int(r), int(p), 32)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

type sealer struct {
	aead   cipher.AEAD
	header []byte
	prefix []byte
	index  uint64
}

func (s *sealer) nonce(final bool) ([]byte, error) {
	if s.index > maxChunks {
		return nil, errors.New("backup: file too large")
	}
	n := make([]byte, 12)
	copy(n, s.prefix)
	binary.BigEndian.PutUint32(n[prefixSize:], uint32(s.index))
	if final {
		n[11] = finalFlag
	} else {
		n[11] = notFinalFlag
	}
	return n, nil
}

// Writer encrypts what is written to it. Close must be called to write the
// final chunk; without it the file does not decrypt.
type Writer struct {
	w      io.Writer
	s      sealer
	buf    []byte
	out    []byte
	closed bool
}

// NewWriter writes the header to w and returns a Writer encrypting with a
// key derived from passphrase.
func NewWriter(w io.Writer, passphrase string) (*Writer, error) {
	if len(passphrase) < MinPassphrase {
		return nil, fmt.Errorf("the passphrase must be at least %d characters", MinPassphrase)
	}
	header := make([]byte, 0, headerSize)
	header = append(header, magic...)
	header = append(header, formatV1, byte(logN), scryptR, scryptP)
	rnd := make([]byte, saltSize+prefixSize)
	if _, err := rand.Read(rnd); err != nil {
		return nil, err
	}
	header = append(header, rnd...)
	aead, err := deriveKey(passphrase, rnd[:saltSize], uint8(logN), scryptR, scryptP)
	if err != nil {
		return nil, err
	}
	if _, err := w.Write(header); err != nil {
		return nil, err
	}
	return &Writer{w: w, s: sealer{aead: aead, header: header, prefix: header[headerSize-prefixSize:]},
		buf: make([]byte, 0, chunkSize)}, nil
}

// Write buffers p and writes every full chunk except the last, which Close
// writes with the final flag.
func (w *Writer) Write(p []byte) (int, error) {
	if w.closed {
		return 0, errors.New("backup: write after close")
	}
	n := 0
	for len(p) > 0 {
		if len(w.buf) == chunkSize {
			if err := w.flush(false); err != nil {
				return n, err
			}
		}
		k := copy(w.buf[len(w.buf):chunkSize], p)
		w.buf = w.buf[:len(w.buf)+k]
		p = p[k:]
		n += k
	}
	return n, nil
}

func (w *Writer) flush(final bool) error {
	nonce, err := w.s.nonce(final)
	if err != nil {
		return err
	}
	w.out = w.s.aead.Seal(w.out[:0], nonce, w.buf, w.s.header)
	w.s.index++
	w.buf = w.buf[:0]
	_, err = w.w.Write(w.out)
	return err
}

// Close writes the final chunk. It does not close the underlying writer.
func (w *Writer) Close() error {
	if w.closed {
		return nil
	}
	w.closed = true
	return w.flush(true)
}

// Reader decrypts a file written by Writer.
type Reader struct {
	r    *bufio.Reader
	s    sealer
	in   []byte
	out  []byte
	pos  int
	done bool
}

// NewReader reads the header from r and derives the key. A wrong passphrase
// is only noticed by the first Read.
func NewReader(r io.Reader, passphrase string) (*Reader, error) {
	header := make([]byte, headerSize)
	if _, err := io.ReadFull(r, header); err != nil {
		return nil, ErrDecrypt
	}
	if string(header[:len(magic)]) != magic {
		return nil, errors.New("this is not a Copperforge backup file")
	}
	o := len(magic)
	if header[o] != formatV1 {
		return nil, fmt.Errorf("unsupported backup format version %d", header[o])
	}
	n, rr, p := header[o+1], header[o+2], header[o+3]
	if n < 10 || n > maxLogN || rr == 0 || rr > 16 || p == 0 || p > 4 {
		return nil, errors.New("backup header has unsupported key parameters")
	}
	salt := header[o+4 : o+4+saltSize]
	aead, err := deriveKey(passphrase, salt, n, rr, p)
	if err != nil {
		return nil, err
	}
	return &Reader{r: bufio.NewReaderSize(r, chunkSize+tagSize+1),
		s:  sealer{aead: aead, header: header, prefix: header[headerSize-prefixSize:]},
		in: make([]byte, chunkSize+tagSize)}, nil
}

// Read returns decrypted data. It returns ErrDecrypt for any authentication
// failure, including a file that ends before its final chunk.
func (r *Reader) Read(p []byte) (int, error) {
	for r.pos == len(r.out) {
		if r.done {
			return 0, io.EOF
		}
		if err := r.next(); err != nil {
			return 0, err
		}
	}
	n := copy(p, r.out[r.pos:])
	r.pos += n
	return n, nil
}

func (r *Reader) next() error {
	n, err := io.ReadFull(r.r, r.in)
	final := false
	switch {
	case err == io.ErrUnexpectedEOF || err == io.EOF:
		final = true
	case err != nil:
		return err
	default:
		if _, perr := r.r.Peek(1); perr == io.EOF {
			final = true
		} else if perr != nil {
			return perr
		}
	}
	if n < tagSize {
		return ErrDecrypt
	}
	nonce, err := r.s.nonce(final)
	if err != nil {
		return err
	}
	out, err := r.s.aead.Open(r.out[:0], nonce, r.in[:n], r.s.header)
	if err != nil {
		return ErrDecrypt
	}
	r.s.index++
	r.out, r.pos, r.done = out, 0, final
	return nil
}

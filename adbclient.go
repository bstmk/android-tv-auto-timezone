package main

import (
	"crypto"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/x509"
	"encoding/binary"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"time"
)

const (
	aCNXN = 0x4e584e43
	aAUTH = 0x48545541
	aOPEN = 0x4e45504f
	aOKAY = 0x59414b4f
	aCLSE = 0x45534c43
	aWRTE = 0x45545257

	adbVersion = 0x01000001
	adbMaxData = 256 * 1024

	authToken     = 1
	authSignature = 2
	authRSAPUBKEY = 3
)

type packet struct {
	cmd  uint32
	arg0 uint32
	arg1 uint32
	data []byte
}

func loadPrivateKey(path string) (*rsa.PrivateKey, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	block, _ := pem.Decode(b)
	if block == nil {
		return nil, fmt.Errorf("no PEM data in %s", path)
	}
	if key, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return key, nil
	}
	k, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("parse private key: %w", err)
	}
	rsaKey, ok := k.(*rsa.PrivateKey)
	if !ok {
		return nil, fmt.Errorf("not an RSA private key")
	}
	return rsaKey, nil
}

func pubPathForKey(keyPath string) string {
	if strings.HasSuffix(keyPath, ".pub") {
		return keyPath
	}
	return keyPath + ".pub"
}

func adbShell(addr string, key *rsa.PrivateKey, pubPath, command string, offerKey bool, timeout time.Duration) (string, error) {
	d := net.Dialer{Timeout: 8 * time.Second}
	conn, err := d.Dial("tcp", addr)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(timeout))

	if err := writePacket(conn, packet{cmd: aCNXN, arg0: adbVersion, arg1: adbMaxData, data: []byte("host::\x00")}); err != nil {
		return "", err
	}

	authenticated := false
	offered := false
	for !authenticated {
		p, err := readPacket(conn)
		if err != nil {
			return "", fmt.Errorf("auth read: %w", err)
		}
		switch p.cmd {
		case aCNXN:
			authenticated = true
		case aAUTH:
			if p.arg0 != authToken {
				return "", fmt.Errorf("unexpected AUTH type %d", p.arg0)
			}
			if offered {
				return "", fmt.Errorf("adbd rejected offered key")
			}
			sig, err := signToken(key, p.data)
			if err != nil {
				return "", err
			}
			if err := writePacket(conn, packet{cmd: aAUTH, arg0: authSignature, data: sig}); err != nil {
				return "", err
			}
			p2, err := readPacket(conn)
			if err != nil {
				return "", fmt.Errorf("auth reply: %w", err)
			}
			if p2.cmd == aCNXN {
				authenticated = true
				break
			}
			if p2.cmd != aAUTH {
				return "", fmt.Errorf("expected CNXN or AUTH, got 0x%x", p2.cmd)
			}
			if !offerKey {
				return "", fmt.Errorf("adbd rejected key (not yet authorized)")
			}
			pubBytes, err := os.ReadFile(pubPath)
			if err != nil {
				return "", fmt.Errorf("rejected key and cannot offer public key: %w", err)
			}
			pubBytes = append(append([]byte{}, bytesTrimRight(pubBytes)...), 0)
			_ = conn.SetDeadline(time.Now().Add(90 * time.Second))
			if err := writePacket(conn, packet{cmd: aAUTH, arg0: authRSAPUBKEY, data: pubBytes}); err != nil {
				return "", err
			}
			offered = true
			p3, err := readPacket(conn)
			if err != nil {
				return "", fmt.Errorf("waiting for key approval: %w", err)
			}
			if p3.cmd != aCNXN {
				return "", fmt.Errorf("key was not approved, got 0x%x", p3.cmd)
			}
			authenticated = true
		default:
			return "", fmt.Errorf("unexpected handshake cmd 0x%x", p.cmd)
		}
	}

	localID := uint32(1)
	dest := []byte("shell:" + command + "\x00")
	if err := writePacket(conn, packet{cmd: aOPEN, arg0: localID, data: dest}); err != nil {
		return "", err
	}

	var out []byte
	opened := false
	for {
		p, err := readPacket(conn)
		if err != nil {
			if !opened {
				return string(out), fmt.Errorf("open shell: %w", err)
			}
			return string(out), err
		}
		switch p.cmd {
		case aOKAY:
			if p.arg1 != localID {
				continue
			}
			opened = true
		case aWRTE:
			if p.arg1 != localID {
				continue
			}
			out = append(out, p.data...)
			if err := writePacket(conn, packet{cmd: aOKAY, arg0: localID, arg1: p.arg0}); err != nil {
				return string(out), err
			}
		case aCLSE:
			_ = writePacket(conn, packet{cmd: aCLSE, arg0: localID, arg1: p.arg0})
			if !opened && len(out) == 0 {
				return "", fmt.Errorf("shell failed to open")
			}
			return string(out), nil
		default:
			return string(out), fmt.Errorf("unexpected stream cmd 0x%x", p.cmd)
		}
	}
}

func bytesTrimRight(b []byte) []byte {
	for len(b) > 0 && (b[len(b)-1] == 0 || b[len(b)-1] == '\n' || b[len(b)-1] == '\r') {
		b = b[:len(b)-1]
	}
	return b
}

func signToken(key *rsa.PrivateKey, token []byte) ([]byte, error) {
	// adbd uses RSA_verify(NID_sha1, token, ...) so the 20-byte token
	// is already the digest. Do not hash it again.
	if len(token) != sha1.Size {
		return nil, fmt.Errorf("unexpected auth token length %d", len(token))
	}
	return rsa.SignPKCS1v15(nil, key, crypto.SHA1, token)
}

func writePacket(w io.Writer, p packet) error {
	var hdr [24]byte
	binary.LittleEndian.PutUint32(hdr[0:4], p.cmd)
	binary.LittleEndian.PutUint32(hdr[4:8], p.arg0)
	binary.LittleEndian.PutUint32(hdr[8:12], p.arg1)
	binary.LittleEndian.PutUint32(hdr[12:16], uint32(len(p.data)))
	binary.LittleEndian.PutUint32(hdr[16:20], checksum(p.data))
	binary.LittleEndian.PutUint32(hdr[20:24], p.cmd^0xffffffff)
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	if len(p.data) > 0 {
		_, err := w.Write(p.data)
		return err
	}
	return nil
}

func readPacket(r io.Reader) (packet, error) {
	var hdr [24]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return packet{}, err
	}
	cmd := binary.LittleEndian.Uint32(hdr[0:4])
	arg0 := binary.LittleEndian.Uint32(hdr[4:8])
	arg1 := binary.LittleEndian.Uint32(hdr[8:12])
	n := binary.LittleEndian.Uint32(hdr[12:16])
	sum := binary.LittleEndian.Uint32(hdr[16:20])
	magic := binary.LittleEndian.Uint32(hdr[20:24])
	if magic != cmd^0xffffffff {
		return packet{}, fmt.Errorf("bad adb magic cmd=0x%x magic=0x%x", cmd, magic)
	}
	if n > adbMaxData {
		return packet{}, fmt.Errorf("adb payload too large: %d", n)
	}
	var data []byte
	if n > 0 {
		data = make([]byte, n)
		if _, err := io.ReadFull(r, data); err != nil {
			return packet{}, err
		}
		// Protocol 0x01000001+ skips checksums and often sends 0.
		if sum != 0 && checksum(data) != sum {
			return packet{}, fmt.Errorf("adb checksum mismatch")
		}
	}
	return packet{cmd: cmd, arg0: arg0, arg1: arg1, data: data}, nil
}

func checksum(data []byte) uint32 {
	var s uint32
	for _, b := range data {
		s += uint32(b)
	}
	return s
}

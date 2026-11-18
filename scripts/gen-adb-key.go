// Generate an Android ADB key pair (PEM private key + Android-format .pub).
//
// Usage: go run ./scripts/gen-adb-key.go <private-key-path>
// Writes <path> and <path>.pub. Refuses to overwrite an existing key.
package main

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/pem"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
)

const (
	rsaBits    = 2048
	modBytes   = rsaBits / 8
	modWords   = modBytes / 4
	pubComment = "tzauto@localhost"
)

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintf(os.Stderr, "usage: go run ./scripts/gen-adb-key.go <private-key-path>\n")
		os.Exit(2)
	}
	path := os.Args[1]
	pubPath := path + ".pub"
	for _, p := range []string{path, pubPath} {
		if _, err := os.Stat(p); err == nil {
			fmt.Fprintf(os.Stderr, "refusing to overwrite %s\n", p)
			os.Exit(1)
		}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		fmt.Fprintf(os.Stderr, "mkdir: %v\n", err)
		os.Exit(1)
	}

	key, err := rsa.GenerateKey(rand.Reader, rsaBits)
	if err != nil {
		fmt.Fprintf(os.Stderr, "generate key: %v\n", err)
		os.Exit(1)
	}

	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		fmt.Fprintf(os.Stderr, "marshal key: %v\n", err)
		os.Exit(1)
	}
	block := &pem.Block{Type: "PRIVATE KEY", Bytes: der}
	if err := os.WriteFile(path, pem.EncodeToMemory(block), 0o600); err != nil {
		fmt.Fprintf(os.Stderr, "write %s: %v\n", path, err)
		os.Exit(1)
	}

	pub, err := encodeAndroidPub(key, pubComment)
	if err != nil {
		fmt.Fprintf(os.Stderr, "encode public key: %v\n", err)
		os.Exit(1)
	}
	if err := os.WriteFile(pubPath, []byte(pub), 0o644); err != nil {
		fmt.Fprintf(os.Stderr, "write %s: %v\n", pubPath, err)
		os.Exit(1)
	}
	fmt.Printf("wrote %s and %s\n", path, pubPath)
}

func encodeAndroidPub(key *rsa.PrivateKey, comment string) (string, error) {
	n := key.N
	e := key.E
	if n.BitLen() > rsaBits {
		return "", fmt.Errorf("modulus too large: %d bits", n.BitLen())
	}

	nBytes := make([]byte, modBytes)
	nb := n.Bytes()
	copy(nBytes[modBytes-len(nb):], nb)
	// Android format stores the modulus in little-endian.
	nLE := reverse(nBytes)

	n0 := binary.LittleEndian.Uint32(nLE[:4])
	n0inv := uint32(0)
	if n0 != 0 {
		n0inv = uint32(-modInverse32(n0))
	}

	// rr = R^2 mod n, with R = 2^2048, stored little-endian.
	r := new(big.Int).Lsh(big.NewInt(1), uint(rsaBits))
	rr := new(big.Int).Exp(r, big.NewInt(2), n)
	rrBytes := make([]byte, modBytes)
	rb := rr.Bytes()
	copy(rrBytes[modBytes-len(rb):], rb)
	rrLE := reverse(rrBytes)

	buf := make([]byte, 4+4+modBytes+modBytes+4)
	binary.LittleEndian.PutUint32(buf[0:4], uint32(modWords))
	binary.LittleEndian.PutUint32(buf[4:8], n0inv)
	copy(buf[8:8+modBytes], nLE)
	copy(buf[8+modBytes:8+2*modBytes], rrLE)
	binary.LittleEndian.PutUint32(buf[8+2*modBytes:], uint32(e))

	return base64.StdEncoding.EncodeToString(buf) + " " + comment, nil
}

func reverse(b []byte) []byte {
	out := make([]byte, len(b))
	for i := range b {
		out[len(b)-1-i] = b[i]
	}
	return out
}

func modInverse32(a uint32) uint32 {
	// Modular inverse of a mod 2^32 (a must be odd).
	var x uint32 = 1
	for i := 0; i < 5; i++ { // Hensel lifting, 2^1 -> 2^32
		x = x * (2 - a*x)
	}
	return x
}

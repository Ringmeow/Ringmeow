package main

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"time"
)

func savePublicCert(dir, name string, der []byte) error {
	return writeCertFile(dir, name, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}
func writeCertFile(dir, name string, data []byte) error {
	tmp, err := os.CreateTemp(dir, ".public-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err = tmp.Write(data); err == nil {
		err = tmp.Sync()
	}
	closeErr := tmp.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(tmp.Name(), filepath.Join(dir, name))
}

// Only the installer marks generated material. Never infer ownership from a CN.
func renewGeneratedCertificate(dir string, now time.Time) error {
	marker, err := os.ReadFile(filepath.Join(dir, "generated.sha256"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	data, err := os.ReadFile(filepath.Join(dir, "server.crt"))
	if err != nil {
		return err
	}
	if strings.TrimSpace(string(marker)) != fmt.Sprintf("%x", sha256.Sum256(data)) {
		return nil
	}
	key, err := os.ReadFile(filepath.Join(dir, "server.key"))
	if err != nil {
		return err
	}
	pair, err := tls.X509KeyPair(data, key)
	if err != nil {
		return err
	}
	cert, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil || cert.NotAfter.After(now.AddDate(0, 0, 30)) {
		return err
	}
	cert.SerialNumber, err = rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return err
	}
	cert.NotBefore = now.Add(-5 * time.Minute)
	cert.NotAfter = now.AddDate(1, 0, 0)
	der, err := x509.CreateCertificate(rand.Reader, cert, cert, cert.PublicKey, pair.PrivateKey)
	if err != nil {
		return err
	}
	fresh := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	if err = writeCertFile(dir, "server.crt", fresh); err != nil {
		return err
	}
	return writeCertFile(dir, "generated.sha256", []byte(fmt.Sprintf("%x\n", sha256.Sum256(fresh))))
}

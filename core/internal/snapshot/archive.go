package snapshot

import (
	"archive/tar"
	"compress/gzip"
	"crypto/ecdh"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"
)

// ArchiveFormat is the snapshot archive schema version.
const ArchiveFormat = 1

const (
	metaEntryName    = "meta.json"
	payloadEntryName = "payload.tar.gz.age"
)

// Meta is the unencrypted header entry of a snapshot archive. It carries no
// instance names or user data—only key derivation metadata so a password can be
// verified before decrypting the payload.
type Meta struct {
	Format       int    `json:"format"`
	CreatedAt    string `json:"created_at"`
	KDF          string `json:"kdf"`
	PublicKey    string `json:"public_key"`
	AgeRecipient string `json:"age_recipient"`
}

// Manifest is stored inside the encrypted payload as snapshot.json.
type Manifest struct {
	Format      int                `json:"format"`
	CreatedAt   string             `json:"created_at"`
	CoreVersion string             `json:"core_version"`
	Install     string             `json:"install"`
	Instances   []ManifestInstance `json:"instances"`
}

// ManifestInstance lists one backed-up ready instance inside snapshot.json.
type ManifestInstance struct {
	Name      string `json:"name"`
	HasDB     bool   `json:"has_db"`
	HasVolume bool   `json:"has_volume"`
}

// ReadMeta reads only meta.json from a snapshot .tar archive without decrypting.
func ReadMeta(archivePath string) (Meta, error) {
	f, err := os.Open(archivePath)
	if err != nil {
		return Meta{}, err
	}
	defer func() { _ = f.Close() }()

	tr := tar.NewReader(f)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return Meta{}, errors.New("в архиве снимка нет meta.json")
		}
		if err != nil {
			return Meta{}, fmt.Errorf("чтение архива снимка: %w", err)
		}
		if hdr.Name == metaEntryName {
			var m Meta
			if err := json.NewDecoder(io.LimitReader(tr, 64<<10)).Decode(&m); err != nil {
				return Meta{}, fmt.Errorf("meta.json повреждён: %w", err)
			}
			if m.Format != ArchiveFormat {
				return Meta{}, fmt.Errorf("неподдерживаемый формат снимка: %d", m.Format)
			}
			return m, nil
		}
	}
}

// WriteArchive builds payload.tar.gz.age in workDir and writes the final
// uncompressed .tar (meta.json + payload.tar.gz.age) atomically to archivePath.
func WriteArchive(archivePath string, workDir string, meta Meta, pubKey []byte, now time.Time, writePayload func(tw *tar.Writer) error) (int64, error) {
	payloadPath := filepath.Join(workDir, payloadEntryName)
	pf, err := os.OpenFile(payloadPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return 0, err
	}
	cleanupPayload := true
	defer func() {
		if cleanupPayload {
			_ = pf.Close()
			_ = os.Remove(payloadPath)
		}
	}()

	ageWriter, err := Encrypt(pubKey, pf)
	if err != nil {
		return 0, err
	}
	gzWriter := gzip.NewWriter(ageWriter)
	innerTar := tar.NewWriter(gzWriter)
	if err := writePayload(innerTar); err != nil {
		_ = innerTar.Close()
		_ = gzWriter.Close()
		_ = ageWriter.Close()
		return 0, err
	}
	if err := innerTar.Close(); err != nil {
		return 0, err
	}
	if err := gzWriter.Close(); err != nil {
		return 0, err
	}
	if err := ageWriter.Close(); err != nil {
		return 0, err
	}
	if err := pf.Close(); err != nil {
		return 0, err
	}
	cleanupPayload = false
	defer func() { _ = os.Remove(payloadPath) }()

	pInfo, err := os.Stat(payloadPath)
	if err != nil {
		return 0, err
	}

	metaBytes, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return 0, err
	}

	if err := os.MkdirAll(filepath.Dir(archivePath), 0o755); err != nil {
		return 0, err
	}
	tmpPath := archivePath + ".tmp"
	out, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return 0, err
	}
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = out.Close()
			_ = os.Remove(tmpPath)
		}
	}()

	outerTar := tar.NewWriter(out)
	if err := writeTarBytes(outerTar, metaEntryName, metaBytes, now); err != nil {
		return 0, err
	}

	srcPayload, err := os.Open(payloadPath)
	if err != nil {
		return 0, err
	}
	defer func() { _ = srcPayload.Close() }()

	if err := outerTar.WriteHeader(&tar.Header{
		Name:    payloadEntryName,
		Mode:    0o600,
		Size:    pInfo.Size(),
		ModTime: now,
	}); err != nil {
		return 0, err
	}
	if _, err := io.Copy(outerTar, srcPayload); err != nil {
		return 0, err
	}
	if err := outerTar.Close(); err != nil {
		return 0, err
	}
	if err := out.Sync(); err != nil {
		return 0, err
	}
	if err := out.Close(); err != nil {
		return 0, err
	}
	if err := os.Rename(tmpPath, archivePath); err != nil {
		return 0, err
	}
	cleanupTmp = false
	finalInfo, err := os.Stat(archivePath)
	if err != nil {
		return 0, err
	}
	return finalInfo.Size(), nil
}

func writeTarBytes(tw *tar.Writer, name string, data []byte, mod time.Time) error {
	if err := tw.WriteHeader(&tar.Header{
		Name:    name,
		Mode:    0o644,
		Size:    int64(len(data)),
		ModTime: mod,
	}); err != nil {
		return err
	}
	_, err := tw.Write(data)
	return err
}

func writeTarFile(tw *tar.Writer, tarName, srcPath string, mod time.Time) error {
	st, err := os.Stat(srcPath)
	if err != nil {
		return err
	}
	f, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()

	if err := tw.WriteHeader(&tar.Header{
		Name:    tarName,
		Mode:    0o644,
		Size:    st.Size(),
		ModTime: mod,
	}); err != nil {
		return err
	}
	_, err = io.Copy(tw, f)
	return err
}

// OpenEncryptedPayload opens payload.tar.gz.age inside archivePath, decrypts it
// with priv and returns a tar.Reader over the inner snapshot contents.
func OpenEncryptedPayload(archivePath string, priv *ecdh.PrivateKey) (*tar.Reader, func() error, error) {
	f, err := os.Open(archivePath)
	if err != nil {
		return nil, nil, err
	}
	outer := tar.NewReader(f)
	found := false
	for {
		hdr, err := outer.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			_ = f.Close()
			return nil, nil, fmt.Errorf("чтение архива снимка: %w", err)
		}
		if hdr.Name == payloadEntryName {
			found = true
			break
		}
	}
	if !found {
		_ = f.Close()
		return nil, nil, errors.New("в архиве снимка нет payload.tar.gz.age")
	}

	decReader, err := Decrypt(priv, outer)
	if err != nil {
		_ = f.Close()
		return nil, nil, fmt.Errorf("расшифровка снимка: %w", err)
	}
	gzReader, err := gzip.NewReader(decReader)
	if err != nil {
		_ = f.Close()
		return nil, nil, fmt.Errorf("распаковка снимка: %w", err)
	}
	closeFn := func() error {
		err1 := gzReader.Close()
		err2 := f.Close()
		if err1 != nil {
			return err1
		}
		return err2
	}
	return tar.NewReader(gzReader), closeFn, nil
}

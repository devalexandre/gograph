// Package manifest grava e lê manifestos (<arquivo>.manifest.json) ao lado
// dos datasets gerados pelo gograph para rastreabilidade completa.
package manifest

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"time"
)

type Manifest struct {
	Command      string                     `json:"command"`
	GitCommit    string                     `json:"git_commit"`
	CreatedAt    string                     `json:"created_at"`
	Output       string                     `json:"output"`
	SHA256       string                     `json:"sha256"`
	Total        int                        `json:"total"`
	CountsByType map[string]int             `json:"counts_by_type"`
	CountsByRepo map[string]int             `json:"counts_by_repo"`
	Inputs       map[string]json.RawMessage `json:"inputs,omitempty"`
}

// Write calcula o sha256 de outPath e grava outPath + ".manifest.json".
func Write(outPath string, m Manifest) error {
	sum, err := FileSHA256(outPath)
	if err != nil {
		return err
	}
	m.Output = outPath
	m.SHA256 = sum
	if m.CreatedAt == "" {
		m.CreatedAt = time.Now().UTC().Format(time.RFC3339)
	}
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(outPath+".manifest.json", data, 0o644)
}

func FileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

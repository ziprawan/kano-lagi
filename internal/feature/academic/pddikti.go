package academic

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"kano/internal/bot"
	"kano/internal/platform"
)

const (
	pddiktiOrigin    = "https://pddikti.kemdiktisaintek.go.id"
	pddiktiSearchURL = pddiktiOrigin + "/api/pencarian/enc/all/"
	pddiktiMaxBytes  = 4 << 20
)

// ErrNoPddiktiKey is returned when PDDikti responds with an encrypted payload
// and PDDIKTI_KEY / PDDIKTI_IV have not been configured.
var ErrNoPddiktiKey = errors.New("kunci dekripsi PDDIKTI belum diatur")

// Upstream PDDikti JSON shapes (note: "sinkatan_pt" is PDDikti's own spelling).
type pddiktiResponse struct {
	Status string              `json:"status"`
	Data   pddiktiSearchResult `json:"data"`
}

type pddiktiSearchResult struct {
	Mahasiswa []struct {
		Nama        string `json:"nama"`
		NIM         string `json:"nim"`
		NamaPT      string `json:"nama_pt"`
		SingkatanPT string `json:"sinkatan_pt"`
		NamaProdi   string `json:"nama_prodi"`
	} `json:"mahasiswa"`
	Dosen []struct {
		Nama        string `json:"nama"`
		NIDN        string `json:"nidn"`
		NUPTK       string `json:"nuptk"`
		NamaPT      string `json:"nama_pt"`
		SingkatanPT string `json:"sinkatan_pt"`
		NamaProdi   string `json:"nama_prodi"`
	} `json:"dosen"`
	PT []struct {
		Kode        string `json:"kode"`
		NamaSingkat string `json:"nama_singkat"`
		Nama        string `json:"nama"`
	} `json:"pt"`
	Prodi []struct {
		Nama      string `json:"nama"`
		Jenjang   string `json:"jenjang"`
		PT        string `json:"pt"`
		PTSingkat string `json:"pt_singkat"`
	} `json:"prodi"`
}

func (r pddiktiSearchResult) isEmpty() bool {
	return len(r.Mahasiswa)+len(r.Dosen)+len(r.PT)+len(r.Prodi) == 0
}

func (f *Feature) registerPddikti(r *bot.Router) {
	r.RegisterCommand(bot.Command{
		Name:        "pddikti",
		Aliases:     []string{"diddy"},
		Category:    "Akademik",
		Summary:     "Cari mahasiswa, dosen, prodi, atau kampus di PDDikti",
		Usage:       "{prefix}pddikti <kata_kunci>",
		Description: "Mencari data mahasiswa, dosen, program studi, dan perguruan tinggi langsung dari PDDikti (maksimal 10 hasil per kategori).",
		Scope:       bot.ScopeAny,
		Access:      bot.AccessAll,
		Run:         f.handlePddikti,
	})
}

func (f *Feature) handlePddikti(ctx context.Context, c *bot.Context) error {
	query := strings.TrimSpace(c.Cmd.RawArgs)
	if query == "" {
		_, _ = c.QuoteReplyf(ctx, "Masukkan kata kunci pencarian. Contoh: `%spddikti Institut Teknologi Bandung`", c.Cmd.Prefix)
		return nil
	}

	res, err := f.searchPddikti(ctx, query)
	if err != nil {
		if errors.Is(err, ErrNoPddiktiKey) {
			_, _ = c.QuoteReply(ctx, "Fitur PDDikti belum dikonfigurasi oleh pemilik bot (kunci dekripsi belum diatur).")
			return nil
		}
		_, _ = c.QuoteReply(ctx, "Gagal mengambil data dari PDDikti. Silakan coba lagi nanti.")
		return err
	}
	if res.isEmpty() {
		_, _ = c.QuoteReply(ctx, "Data tidak ditemukan di PDDikti.")
		return nil
	}

	var b strings.Builder
	if len(res.Mahasiswa) > 0 {
		b.WriteString("*Daftar Mahasiswa*\n==============\n\n")
		parts := make([]string, 0, min(10, len(res.Mahasiswa)))
		for i := range min(10, len(res.Mahasiswa)) {
			m := res.Mahasiswa[i]
			parts = append(parts, fmt.Sprintf("Nama (NIM): %s (%s)\nProdi - PT: %s - %s (%s)", m.Nama, m.NIM, m.NamaProdi, m.NamaPT, m.SingkatanPT))
		}
		b.WriteString(strings.Join(parts, "\n----------\n") + "\n\n")
	}
	if len(res.Dosen) > 0 {
		b.WriteString("*Daftar Dosen*\n==========\n\n")
		parts := make([]string, 0, min(10, len(res.Dosen)))
		for i := range min(10, len(res.Dosen)) {
			d := res.Dosen[i]
			parts = append(parts, fmt.Sprintf("Nama - NIDN: %s - %s\nNUPTK: %s\nProdi - PT: %s - %s (%s)", d.Nama, d.NIDN, d.NUPTK, d.NamaProdi, d.NamaPT, d.SingkatanPT))
		}
		b.WriteString(strings.Join(parts, "\n----------\n") + "\n\n")
	}
	if len(res.PT) > 0 {
		b.WriteString("*Daftar Perguruan Tinggi*\n====================\n\n")
		parts := make([]string, 0, min(10, len(res.PT)))
		for i := range min(10, len(res.PT)) {
			pt := res.PT[i]
			parts = append(parts, fmt.Sprintf("Nama: %s (%s)\nKode: %s", pt.Nama, pt.NamaSingkat, pt.Kode))
		}
		b.WriteString(strings.Join(parts, "\n----------\n") + "\n\n")
	}
	if len(res.Prodi) > 0 {
		b.WriteString("*Daftar Program Studi*\n===================\n\n")
		parts := make([]string, 0, min(10, len(res.Prodi)))
		for i := range min(10, len(res.Prodi)) {
			pr := res.Prodi[i]
			parts = append(parts, fmt.Sprintf("Nama: %s - %s\nPerguruan Tinggi: %s (%s)", pr.Jenjang, pr.Nama, pr.PT, pr.PTSingkat))
		}
		b.WriteString(strings.Join(parts, "\n----------\n") + "\n")
	}

	_, err = c.QuoteReply(ctx, strings.TrimSpace(b.String()))
	return err
}

func (f *Feature) searchPddikti(ctx context.Context, query string) (*pddiktiSearchResult, error) {
	reqURL := pddiktiSearchURL + url.PathEscape(query)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Origin", pddiktiOrigin)
	req.Header.Set("Referer", pddiktiOrigin+"/")
	req.Header.Set("User-Agent", platform.UserAgent)

	resp, err := f.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("pddikti mengembalikan status HTTP %s", resp.Status)
	}
	body, err := platform.ReadLimited(resp.Body, pddiktiMaxBytes)
	if err != nil {
		return nil, err
	}

	// First try plain JSON object response.
	var plain pddiktiResponse
	if err := json.Unmarshal(body, &plain); err == nil {
		return &plain.Data, nil
	}

	// Otherwise PDDikti returned a JSON-encoded base64 AES-CBC ciphertext string.
	var encB64 string
	if err := json.Unmarshal([]byte(strings.TrimSpace(string(body))), &encB64); err != nil {
		return nil, fmt.Errorf("format respons pddikti tidak dikenal: %w", err)
	}
	decrypted, err := decryptPddiktiPayload(encB64, f.pddiktiKey, f.pddiktiIV)
	if err != nil {
		return nil, err
	}

	var result pddiktiSearchResult
	if err := json.Unmarshal(decrypted, &result); err != nil {
		// Some responses wrap the decrypted payload inside {"data": ...}.
		var wrapped pddiktiResponse
		if err2 := json.Unmarshal(decrypted, &wrapped); err2 == nil {
			return &wrapped.Data, nil
		}
		return nil, fmt.Errorf("parse hasil dekripsi pddikti: %w", err)
	}
	return &result, nil
}

func decryptPddiktiPayload(encB64 string, key, iv []byte) ([]byte, error) {
	if len(key) == 0 || len(iv) == 0 {
		return nil, ErrNoPddiktiKey
	}
	if len(iv) != aes.BlockSize {
		return nil, fmt.Errorf("panjang IV AES tidak valid: %d", len(iv))
	}
	ciphertext, err := base64.StdEncoding.DecodeString(encB64)
	if err != nil {
		return nil, fmt.Errorf("decode base64 pddikti: %w", err)
	}
	if len(ciphertext) == 0 || len(ciphertext)%aes.BlockSize != 0 {
		return nil, errors.New("panjang ciphertext pddikti tidak valid")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	out := make([]byte, len(ciphertext))
	cipher.NewCBCDecrypter(block, iv).CryptBlocks(out, ciphertext)
	return pkcs7Unpad(out, aes.BlockSize)
}

func pkcs7Unpad(data []byte, blockSize int) ([]byte, error) {
	if len(data) == 0 || len(data)%blockSize != 0 {
		return nil, errors.New("ukuran blok PKCS7 tidak valid")
	}
	padLen := int(data[len(data)-1])
	if padLen == 0 || padLen > blockSize {
		return nil, errors.New("padding PKCS7 tidak valid")
	}
	for _, b := range data[len(data)-padLen:] {
		if int(b) != padLen {
			return nil, errors.New("padding PKCS7 rusak")
		}
	}
	return data[:len(data)-padLen], nil
}

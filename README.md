# Kano WhatsApp Bot (`kano-v2`)

Bot WhatsApp publik berbahasa Indonesia berbasis **Go 1.27**, `whatsmeow`, **PostgreSQL (`pgx/v5`)**, **`sqlc`**, dan **`goose`**.

---

## Peta Folder

```text
cmd/
  bot/main.go               # Entrypoint bot (wiring, WA connect, cron, graceful shutdown)
  migrate/main.go           # CLI migrasi goose tertanam (up/down/status/create/reset)
  seed/main.go              # CLI seeding/sinkronisasi on-demand (wordle & students Edunex)
db/
  migrations/               # Migrasi SQL berversi (jangan edit file yang sudah diterapkan!)
  queries/                  # Query SQL polos yang dibaca oleh sqlc (1 file per domain)
assets/                     # Font Wordle yang di-embed langsung ke binary
internal/
  store/                    # Kode Go hasil generate sqlc + pool.go (pgxpool & WithTx)
  platform/                 # Config env, HTTP client (+ SSRF guard), WIB clock, cron scheduler
  wa/                       # Wrapper whatsmeow (context-aware, JID LID/PN, unwrap, reply, events)
  bot/                      # Parser argumen, router + middleware (DM/grup/admin/owner/game), help & ping
  feature/
    identity/               # Sinkronisasi kontak, grup, peserta + cache & perintah .rg
    sticker/                # .stk (statis/animasi), .stkline (LINE Store), WebP EXIF builder
    viewonce/               # .vo + approval lewat reaksi emoji
    academic/               # .nim (ITB), .pddikti, & sinkronisasi mahasiswa Edunex terjadwal
    sawit/                  # Game grup .sawit (grow, attack, transfer, leaderboard, stat)
    wordle/                 # Game .wordle harian (5 huruf Inggris, papan JPEG, seeder WordFinderAPI)
    utility/                # .confess/.confesstarget, .enable/.disable, .ta, .redirect
    six/                    # .six (follow/unfollow/list/reminder/unreminder/update), .resolve-subject, & cron
```

---

## Menjalankan dengan Docker Compose (Disarankan untuk VPS)

1. Salin `.env.example` menjadi `.env` lalu isi `OWNER_JID` (dan opsional `POSTGRES_PASSWORD`, `PDDIKTI_KEY`, `PDDIKTI_IV`, `SIX_COOKIE`, `EDUNEX_TOKEN`):
   ```bash
   cp .env.example .env
   ```
2. Bangun dan jalankan semua layanan (`postgres` → `migrate` → `bot`):
   ```bash
   docker compose up --build -d
   ```
3. Pindai QR code WhatsApp pertama kali melalui log bot:
   ```bash
   docker compose logs -f bot
   ```
4. Cek status migrasi kapan saja:
   ```bash
   docker compose run --rm migrate status
   ```

---

## Pengembangan Lokal (Windows PowerShell)

```powershell
# Generate ulang kode Go setelah mengubah db/migrations atau db/queries
go run github.com/sqlc-dev/sqlc/cmd/sqlc@v1.31.1 generate

# Jalankan migrasi database
go run ./cmd/migrate status
go run ./cmd/migrate up

# Tes dan build
go vet ./...
go test -v ./...
go build -o build/bot.exe ./cmd/bot
go build -o build/migrate.exe ./cmd/migrate
go build -o build/seed.exe ./cmd/seed
```

---

## Cara Mengubah Database dengan Aman (`goose` + `sqlc`)

Aturan emas: **jangan pernah mengedit file SQL migrasi yang sudah pernah dijalankan di database produksi/VPS.** Selalu buat file migrasi baru agar perubahan dapat dilacak dan di-rollback.

1. **Buat file migrasi baru** (bekerja offline, tidak butuh koneksi DB):
   ```bash
   go run ./cmd/migrate create tambah_kolom_contoh
   ```
   File baru akan otomatis dibuat di `db/migrations/<timestamp>_tambah_kolom_contoh.sql`.

2. **Tulis SQL perubahan di `-- +goose Up` dan kebalikannya di `-- +goose Down`:**
   ```sql
   -- +goose Up
   ALTER TABLE contacts ADD COLUMN bio text NOT NULL DEFAULT '';

   -- +goose Down
   ALTER TABLE contacts DROP COLUMN bio;
   ```
   *Tips:* Gunakan `text` + `CHECK (...)` alih-alih Postgres `ENUM`, dan `timestamptz` untuk semua kolom waktu agar migrasi selanjutnya selalu mudah.

3. **Tambahkan atau ubah query di `db/queries/<domain>.sql`.**

4. **Generate ulang `internal/store/` dengan `sqlc`:**
   ```bash
   make sqlc
   # atau di PowerShell:
   go run github.com/sqlc-dev/sqlc/cmd/sqlc@v1.31.1 generate
   ```
   Compiler Go (`go test ./...`) akan langsung menunjukkan setiap pemanggil yang terpengaruh.

5. **Uji migrasi maju dan mundur sebelum deploy:**
   ```bash
   go run ./cmd/migrate up
   go run ./cmd/migrate down
   go run ./cmd/migrate up
   ```

6. **Commit** file migrasi baru, query SQL, dan hasil generate `internal/store/*.go` bersamaan.

---

## Seeding Data, Sinkronisasi Edunex & Cookie SIX

### 1. Daftar Kata Wordle (`wordle_words`)
Jalankan CLI `seed wordle` (mengambil daftar kata umum 5 huruf + kata target `dictionary=wordle` dari WordFinderAPI secara langsung, menormalkan ke huruf kapital, dan melakukan bulk upsert idempoten):
```bash
# Melalui Docker Compose (on-demand, tidak berjalan otomatis saat `docker compose up`)
docker compose run --rm seed wordle

# Atau lokal
go run ./cmd/seed wordle
```
Flag opsional: `--targets-only`, `--dict <nama>`, `--words-file <path>`, `--targets-file <path>`, `--delay 200ms`, `--dry-run`. Jika `--words-file` atau `--targets-file` diberikan, proses berjalan sepenuhnya offline dari file `.txt`/`.json` atau direktori `.json` tersebut.

### 2. Data Mahasiswa ITB (`students` via Edunex)
Bot menyinkronkan direktori mahasiswa dari Edunex (`/course/users`, berikut metadata `/course/majors` & `/course/faculties` dengan cadangan peta jurusan tertanam) secara otomatis **setiap tanggal 1 dan 16 pukul 03:00 WIB** (`EDUNEX_SYNC_CRON="0 3 1,16 * *"`, ubah ke `"off"` untuk menonaktifkan):
- Simpan JWT Edunex di `.env` sebagai `EDUNEX_TOKEN` (mendukung dengan atau tanpa awalan `Bearer `; tidak disimpan di database).
- Jika terjadi galat autentikasi (`HTTP 401/403`), bot langsung mengirim peringatan DM ke `OWNER_JID`. Bot juga mengirim pengingat pembaruan 30 hari sebelum klaim `exp` JWT kedaluwarsa.
- Untuk menjalankan sinkronisasi secara manual kapan saja:
  ```bash
  docker compose run --rm seed students
  # atau lokal:
  go run ./cmd/seed students
  ```

### 3. Pemetaan Matkul SIX (`six_subject_map`) & Cookie SIX
`six_subject_map` saat ini belum di-seed otomatis dan direncanakan untuk di-scrape langsung bersama scraper jadwal SIX pada pembaruan berikutnya (tetap dapat ditambah manual via `.resolve-subject KODE=ID`).

Untuk mengatur atau memperbarui cookie SIX (`khongguan`), kirim perintah ini lewat **chat pribadi (DM)** dari akun `OWNER_JID`:
```text
.six update <nilai_cookie_khongguan>
```
Cookie disimpan di tabel `app_state` dan otomatis diperbarui bila server SIX mengirim cookie rotasi baru.

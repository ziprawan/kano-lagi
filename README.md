# Kano WhatsApp Bot (`kano-v2`)

Bot WhatsApp publik berbahasa Indonesia berbasis **Go 1.27**, `whatsmeow`, **PostgreSQL (`pgx/v5`)**, **`sqlc`**, dan **`goose`**.

---

## Peta Folder

```text
cmd/
  bot/main.go               # Entrypoint bot (wiring, WA connect, cron, graceful shutdown)
  migrate/main.go           # CLI migrasi goose tertanam (up/down/status/create/reset)
  seed/main.go              # CLI seeding/sinkronisasi on-demand (wordle & students Edunex)
  updater/main.go           # Daemon host Unix-socket untuk perintah .update (systemd)
deploy/
  kano-updater.service      # Template unit systemd untuk layanan host updater
db/
  migrations/               # Migrasi SQL berversi (jangan edit file yang sudah diterapkan!)
  queries/                  # Query SQL polos yang dibaca oleh sqlc (1 file per domain)
assets/                     # Font Wordle yang di-embed langsung ke binary
internal/
  store/                    # Kode Go hasil generate sqlc + pool.go (pgxpool & WithTx)
  platform/                 # Config env, HTTP client (+ SSRF guard), WIB clock, cron scheduler
  wa/                       # Wrapper whatsmeow (context-aware, JID LID/PN, unwrap, reply, events)
  bot/                      # Parser argumen, router + middleware (DM/grup/admin/owner/game), help & ping
  updater/                  # Protokol, runner Git/Docker Compose, server & client Unix socket (stdlib-only)
  feature/
    identity/               # Sinkronisasi kontak, grup, peserta + cache & perintah .rg
    sticker/                # .stk (statis/animasi), .stkline (LINE Store), WebP EXIF builder
    viewonce/               # .vo + approval lewat reaksi emoji
    academic/               # .nim (ITB), .pddikti, & sinkronisasi mahasiswa Edunex terjadwal
    sawit/                  # Game grup .sawit (grow, attack, transfer, leaderboard, stat)
    wordle/                 # Game .wordle harian (5 huruf Inggris, papan JPEG, seeder WordFinderAPI)
    utility/                # .confess/.confesstarget, .enable/.disable, .ta, .redirect
    updater/                # Perintah owner .update + konfirmasi pasca-restart via app_state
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

## Seeding Data & Cookie SIX

- **`wordle_words`:** jalankan `docker compose run --rm seed wordle` (atau `go run ./cmd/seed wordle`). Gunakan `--words-file` / `--targets-file` untuk impor offline.
- **`students`:** atur `EDUNEX_TOKEN` di `.env` (otomatis sinkron tiap tanggal 1 & 16 pukul 03:00 WIB), atau jalankan manual `docker compose run --rm seed students` (`go run ./cmd/seed students`).
- **`six_subject_map`:** belum di-seed otomatis; tambah manual lewat `.resolve-subject KODE=ID` (akan di-scrape otomatis bersama scraper jadwal SIX nanti).

Untuk mengatur/memperbarui cookie SIX (`khongguan`), kirim `.six update <cookie>` via **DM** dari `OWNER_JID`.

---

## Pembaruan Bot Otomatis (`.update` + `systemd`)

Perintah `.update` (khusus `OWNER_JID`) memeriksa commit baru di `origin/main` lewat daemon host `kano-updater` (Unix socket). Jika sudah terbaru, proses langsung berhenti; jika ada pembaruan, daemon menjalankan `git pull --ff-only`, build ulang `migrate` & `bot`, `migrate up`, dan restart `bot` dengan konfirmasi otomatis saat bot kembali online.

Setup sekali di VPS:

```bash
# 1. Tambahkan token acak ke .env
echo "UPDATER_TOKEN=\"$(openssl rand -hex 32)\"" >> .env

# 2. Build binary host kano-updater menggunakan Docker (tidak butuh Go 1.27 di host)
mkdir -p "$HOME/.local/bin"
docker build --target updater-bin --output type=local,dest="$HOME/.local/bin" .

# 3. Pasang & aktifkan unit systemd (sesuaikan User/path di deploy/kano-updater.service bila perlu)
sudo cp deploy/kano-updater.service /etc/systemd/system/kano-updater.service
sudo systemctl daemon-reload
sudo systemctl enable --now kano-updater

# 4. Bangun ulang & jalankan bot agar socket /run/kano-updater terpasang
docker compose up -d --build
```

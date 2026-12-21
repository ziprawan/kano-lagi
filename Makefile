SQLC_VERSION := v1.31.1

.PHONY: sqlc build build-linux test vet migrate-up migrate-down migrate-status migrate-create seed-wordle seed-students docker-up docker-down

sqlc:
	go run github.com/sqlc-dev/sqlc/cmd/sqlc@$(SQLC_VERSION) generate

build:
	go build -o build/bot ./cmd/bot
	go build -o build/migrate ./cmd/migrate
	go build -o build/seed ./cmd/seed
	go build -o build/updater ./cmd/updater

build-linux:
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-w -s" -o build/bot-linux ./cmd/bot
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-w -s" -o build/migrate-linux ./cmd/migrate
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-w -s" -o build/seed-linux ./cmd/seed
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-w -s" -o build/updater-linux ./cmd/updater

vet:
	go vet ./...

test:
	go test -v ./...

migrate-up:
	go run ./cmd/migrate up

migrate-down:
	go run ./cmd/migrate down

migrate-status:
	go run ./cmd/migrate status

migrate-create:
	@if [ -z "$(NAME)" ]; then echo "Usage: make migrate-create NAME=add_column"; exit 1; fi
	go run ./cmd/migrate create $(NAME)

seed-wordle:
	go run ./cmd/seed wordle

seed-students:
	go run ./cmd/seed students

docker-up:
	docker compose up --build -d

docker-down:
	docker compose down

.PHONY: help build run stop clean logs test db-shell dev lint deps

help: ## Показать справку
	@grep -E '^[a-zA-Z_-]+:.*?## .*$$' $(MAKEFILE_LIST) | sort | awk 'BEGIN {FS = ":.*?## "}; {printf "\033[36m%-30s\033[0m %s\n", $$1, $$2}'

build: ## Собрать Docker образ
	docker compose build

run: ## Запустить сервис
	docker compose up -d

stop: ## Остановить сервис
	docker compose down

clean: ## Удалить контейнеры с сохранением тома PostgreSQL
	docker compose down

logs: ## Показать логи
	docker compose logs -f migrator

test: ## Запустить тесты
	go test -v ./...

db-shell: ## Подключиться к PostgreSQL
	docker compose exec postgres sh -c 'exec psql -U "$${POSTGRES_USER}" -d "$${POSTGRES_DB}"'

dev: ## Запустить локально с DATABASE_URL из окружения
	@: "$${DATABASE_URL:?Передайте DATABASE_URL в окружении. См. README.md.}"
	go run ./cmd/migrator

lint: ## Проверить Go-код
	go vet ./...

deps: ## Установить зависимости
	go mod download

.DEFAULT_GOAL := help

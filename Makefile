.PHONY: help build run stop clean logs test db-shell dev lint deps

help: ## Показать справку
	@grep -E '^[a-zA-Z_-]+:.*?## .*$$' $(MAKEFILE_LIST) | sort | awk 'BEGIN {FS = ":.*?## "}; {printf "\033[36m%-30s\033[0m %s\n", $$1, $$2}'

build: ## Собрать Docker образ
	docker compose build

run: ## Запустить сервис
	docker compose up -d

stop: ## Остановить сервис
	docker compose down

clean: ## Удалить контейнеры и том PostgreSQL
	docker compose down -v

logs: ## Показать логи
	docker compose logs -f migrator

test: ## Запустить тесты
	go test -v ./...

db-shell: ## Подключиться к PostgreSQL
	docker compose exec postgres psql -U migrator -d migrator

dev: ## Запустить в режиме разработки
	go run ./cmd/migrator

lint: ## Проверить Go-код
	go vet ./...

deps: ## Установить зависимости
	go mod download

.DEFAULT_GOAL := help

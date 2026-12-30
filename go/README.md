# Разработка

- `cmd/clp` — CLI, жизненный цикл службы и восстановление прав на macOS.
- `cmd/clp-gui` — приложение Wails. `gui.go` обновляет состояние интерфейса; `actions.go` принимает пользовательские действия; `notifications.go` отвечает за системные уведомления. Интерфейс не устанавливает туннели сам.
- `internal/proxy` — конфигурация, маршруты и демон. `daemon.go` управляет подключением, `daemon_http.go` обслуживает локальный HTTP API, `daemon_client.go` реализует его клиент, `daemon_log.go` читает порцию журнала.
- `internal/serversetup` и `cmd/clp-awg-server` отвечают за подготовку удалённой стороны; `internal/awg` и `internal/awgserver` — за транспорт; `internal/desktop` — за интеграцию с приложениями.
- `internal/version/VERSION` задаёт версию CLI и пакета macOS. В репозитории нет рабочих маршрутов, ключей или профилей.

## Проверки

Из каталога `go/` на macOS с версией Go из [`go.mod`](go.mod), Xcode Command Line Tools, Node.js и Python 3:

```sh
go test ./...
go test -race ./...
node --experimental-vm-modules --test cmd/clp-gui/frontend-tests/*.test.mjs
python3 tests/gui-bundle-test.py
```

Для тестов используйте [пример конфигурации](testdata/routes.example.json). Проверки реальных серверов запускаются отдельно. Для тестов смены владельца конфигурации и переустановки службы launchd нужна изолированная macOS-среда.

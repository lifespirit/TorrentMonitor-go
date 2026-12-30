# Сборка и установка TorrentMonitor Go

## Требования

Для SQLite-сборки нужны Go 1.22+, C-компилятор, `pkg-config`, SQLite 3 с заголовками и Git. Для режима Chromium нужен установленный локально Chromium.

Arch Linux:

```bash
sudo pacman -S --needed go gcc pkgconf sqlite git
```

Debian/Ubuntu:

```bash
sudo apt install golang-go build-essential pkg-config libsqlite3-dev git
```

## Получение исходников

```bash
git clone --recurse-submodules https://github.com/lifespirit/TorrentMonitor-go.git
cd TorrentMonitor-go
```

Для существующего клона:

```bash
git submodule update --init --recursive
```

Submodule нужен для разработки шаблонов. Встроенные шаблоны уже входят в бинарник.

## Сборка с SQLite

```bash
CGO_ENABLED=1 go build \
  -trimpath \
  -ldflags='-s -w' \
  -o torrentmonitor-go \
  ./cmd/torrentmonitor
```

SQLite требует CGO. Сборка с `CGO_ENABLED=0` может использовать только `TM_STORE=json` или `TM_STORE=memory`.

## Слабые ARM-устройства

Предпочтительно собирать непосредственно на целевом устройстве: это автоматически использует правильную ABI и установленную SQLite.

```bash
GOMAXPROCS=2 CGO_ENABLED=1 go build \
  -trimpath \
  -ldflags='-s -w' \
  -o torrentmonitor-go \
  ./cmd/torrentmonitor
```

На устройстве с небольшим объёмом RAM перед сборкой полезно включить swap/zram. После установки Go и компилятор можно удалить. Для минимальной нагрузки используйте режим **Native HTTP**.

### Кросс-компиляция

SQLite-сборке нужен ARM-кросс-компилятор и ARM-версия SQLite в sysroot. Поэтому рекомендуются нативная сборка на ARM, ARM-контейнер/chroot или CI runner нужной архитектуры.

Без SQLite возможна простая статическая сборка:

```bash
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build \
  -trimpath -ldflags='-s -w' \
  -o torrentmonitor-go-arm64 \
  ./cmd/torrentmonitor
```

Запускайте её с `TM_STORE=json`.

## Chromium

На Arch Linux установите браузер: `sudo pacman -S --needed chromium`. На сервере без графического сеанса он запускается в headless-режиме. Не запускайте TorrentMonitor от root; Chromium сохраняет штатную песочницу.

Опциональные переменные systemd:

```ini
Environment=TM_BROWSER_BINARY=/usr/bin/chromium
Environment=TM_BROWSER_PROFILE_BASE=/var/lib/torrentmonitor/browser
Environment=TM_BROWSER_PLATFORM=headless
```

Без переопределения постоянные профили находятся в `/var/lib/torrentmonitor/.local/share/torrentmonitor-go/browser/`. Этот каталог должен быть доступен на запись пользователю сервиса. Не удаляйте его при обновлении. Профили содержат cookies и другие данные авторизации; ограничьте права доступа и храните резервные копии безопасно.

Включите пароль в настройках панели, затем выберите Chromium в учётных данных трекера и откройте браузер. DevTools доступен только на loopback с динамическим портом; не проксируйте его отдельно. Режим FlareSolverr более не поддерживается, старые записи переключаются вручную.

### Weston Headless (Wayland)

Установите `weston`, запустите отдельный композитор от пользователя сервиса (пример: [torrentmonitor-weston.service](torrentmonitor-weston.service)) и укажите в drop-in TorrentMonitor:

```ini
[Unit]
Requires=torrentmonitor-weston.service
After=torrentmonitor-weston.service

[Service]
Environment=XDG_RUNTIME_DIR=/run/torrentmonitor-wayland
Environment=WAYLAND_DISPLAY=wayland-tm
Environment=TM_BROWSER_PLATFORM=wayland
Environment=TM_BROWSER_BINARY=/usr/bin/chromium
```

При `TM_BROWSER_PLATFORM=wayland` Chromium получает штатный параметр выбора Wayland; отдельная обёртка не нужна. Для X11 укажите `x11` и настройте DISPLAY/Xauthority. Для headless — `headless`. Явная платформа имеет приоритет над прежним `TM_BROWSER_HEADLESS`. Сам Weston работает без монитора; не открывайте наружу интерфейс DevTools.

Реестр профилей доступен независимо от запущенных процессов. Создание ручной вкладки запускает Chromium при необходимости и использует тот же каталог и прокси, что и автоматические вкладки. Закрывается только ручная вкладка. Опрос других вкладок не останавливается; cookies являются общими для одного профиля и сайта. Ручная вкладка в панели остаётся вкладкой CDP-управляемого Chromium, а не отдельным обычным браузером.

Bootstrap 5.3.8 и его MIT-лицензия включены в бинарник, загрузки с CDN не нужны.

## Системный пользователь и каталоги

```bash
sudo install -Dm0755 torrentmonitor-go /usr/bin/torrentmonitor-go
```

Создайте `/etc/sysusers.d/torrentmonitor.conf`:

```ini
u torrentmonitor - "TorrentMonitor Go service" /var/lib/torrentmonitor /usr/bin/nologin
```

Создайте `/etc/tmpfiles.d/torrentmonitor.conf`:

```ini
d /var/lib/torrentmonitor 0750 torrentmonitor torrentmonitor -
```

Примените:

```bash
sudo systemd-sysusers /etc/sysusers.d/torrentmonitor.conf
sudo systemd-tmpfiles --create /etc/tmpfiles.d/torrentmonitor.conf
```

## systemd

```bash
sudo install -Dm0644 docs/torrentmonitor.service \
  /etc/systemd/system/torrentmonitor.service
sudo systemctl daemon-reload
sudo systemctl enable --now torrentmonitor.service
```

Проверка:

```bash
systemctl status torrentmonitor.service
journalctl -u torrentmonitor.service -f
```

База по умолчанию: `/var/lib/torrentmonitor/.local/share/torrentmonitor-go/torrentmonitor.sqlite3`.

Для явной конфигурации выполните `sudo systemctl edit torrentmonitor.service`:

```ini
[Service]
Environment=TM_LISTEN=127.0.0.1:8080
Environment=TM_DATA_FILE=/var/lib/torrentmonitor/torrentmonitor.sqlite3
Environment=TM_TEMPLATE_DIR=/var/lib/torrentmonitor/templates
```

После изменений:

```bash
sudo systemctl daemon-reload
sudo systemctl restart torrentmonitor.service
```

## Обновление

```bash
sudo systemctl stop torrentmonitor.service
sudo install -m0755 torrentmonitor-go /usr/bin/torrentmonitor-go
sudo systemctl start torrentmonitor.service
```

Перед крупным обновлением остановите сервис и сохраните базу вместе с файлами `-wal` и `-shm`, а также каталог постоянных профилей Chromium.

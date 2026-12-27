# P2Call Media

Свой медиасервер для [P2Call](https://github.com/BooperFlow/P2Call): компьютер, VPS, Raspberry Pi или старый телефон, через который идут стримы и трудные звонки. Ставится в несколько кликов.

[English](#english)

- **Раздаёт стримы.** Стример отправляет серверу одну копию, а сервер раздаёт её всем зрителям.
- **Соединяет там, где напрямую не выходит.** Ещё он может прятать IP-адреса участников друг от друга.
- **Работает дома без открытых портов.** К серверу за роутером подключаются напрямую: он сам идёт навстречу каждому, кого вы пустили.
- **Одна ссылка на всё.** Дома P2Call идёт к серверу по домашней сети, вне дома — через интернет. Сменился адрес — ссылка остаётся прежней.
- **Показывает, кто подключён.** Стримеры, зрители и звонки: по какой ссылке, из дома или из интернета, давно ли и с какой скоростью. IP-адреса не показываются.
- **Ничего не видит.** Звук и видео зашифрованы, ключей у сервера нет.

Раздача стримов и смена адреса требуют P2Call 0.15 или новее, а доступ из мобильной сети ко всему — 0.16. Звонки через сервер работают и в прежних версиях.

## Установка

### Телефон с Android

1. Скачайте [`P2Call-Media.apk`](https://github.com/BooperFlow/P2Call-Media/releases/latest/download/P2Call-Media.apk) и откройте его. Нужен Android 8 или новее.
2. Нажмите «Разрешить» в просьбе о работе в фоне, иначе Android через какое-то время остановит сервер.
3. Скопируйте ссылку и вставьте её в P2Call.

Держите телефон на зарядке и в Wi-Fi. Выключить сервер можно переключателем в приложении, кнопкой в уведомлении или плиткой в шторке. После перезагрузки телефона он включится сам.

### Windows

Скачайте [`P2Call-Media.exe`](https://github.com/BooperFlow/P2Call-Media/releases/latest/download/P2Call-Media.exe) и запустите: настройки откроются в браузере. Нажмите «Включить», и сервер заработает на этом компьютере. Программа не подписана платным сертификатом, поэтому Windows может спросить, доверяете ли вы ей: «Подробнее» → «Выполнить в любом случае».

Эта же программа ставит сервер **на другой компьютер или VPS**: введите его адрес, имя и пароль, остальное она сделает сама и откроет настройки. Пароль нигде не сохраняется.

### Linux, VPS, Raspberry Pi

```sh
curl -fsSL https://github.com/BooperFlow/P2Call-Media/releases/latest/download/install.sh | sudo sh -s ru
```

Установщик поставит Docker, если его нет, запустит сервер, откроет порты в экране системы и покажет ссылку. Где Docker не работает, он обойдётся без него. Подходят процессоры x86, ARM и RISC-V, в том числе 32-битные.

Дальше всё настраивает одна команда:

| Команда | Что делает |
|---|---|
| `sudo p2call-media` | Меню: ссылки, QR-код, адрес, лимит, журнал |
| `sudo p2call-media status` | Работает ли сервер и какая у него ссылка |
| `sudo p2call-media who` | Кто сейчас подключён |
| `sudo p2call-media on` и `off` | Включить и выключить |
| `sudo p2call-media update` | Обновить; ссылки сохранятся |
| `sudo p2call-media remove` | Убрать полностью |

<details>
<summary>Docker Compose</summary>

Возьмите [`compose.yaml`](compose.yaml) и выполните:

```sh
docker compose up -d
docker compose exec p2call-media /p2call-media status ru
```

Порты в экране системы в этом случае откройте сами: UDP 3478 и 49160–49400.

</details>

### macOS

Скачайте из [выпуска](https://github.com/BooperFlow/P2Call-Media/releases/latest) файл `p2call-media-macos-arm64` (или `amd64` для Intel) и в Терминале выполните `chmod +x` и сам файл. Настройки откроются в браузере.

## Как подключить P2Call

Вставьте ссылку в P2Call: «Настройки → Аккаунты → ваша база → Медиасервер». Ссылка выглядит так: `turn:логин:пароль@адрес`. Она одна и для дома, и снаружи: P2Call 0.15.1 и новее сам узнаёт у сервера, какой дорогой до него ближе.

Каждому, кому вы даёте сервер, создайте свою ссылку: её можно отозвать, не трогая остальных. Зрителям стрима ссылка не нужна, их пускает сам стример.

## Дома или на VPS

| | Дома | На VPS |
|---|---|---|
| Цена | Бесплатно | От пары евро в месяц |
| Устройства в вашей сети | Очень быстро: стрим не выходит в интернет | Через интернет |
| Много зрителей из интернета | Каждый занимает исходящий канал дома: около 10 Мбит/с на зрителя в Full HD 60 | Канал дома не занят, стример отдаёт одну копию |
| Открытые порты | Не обязательны | Открываются сами, иногда ещё в панели хостинга |

Домашний сервер разгружает компьютер стримера, но не канал: из дома стрим всё равно уходит каждому зрителю отдельно. Если канал узкий, а зрителей много, берите VPS.

Открывать порты не нужно. Приложение и сервер пробиваются друг к другу сами, в том числе из мобильной сети, и по одной дороге идёт всё: стримы, звонки, сообщения и файлы. Для этого с обеих сторон нужны свежие версии: P2Call 0.16 и сервер 0.2.

Ссылка нужна только вам. Когда звонит или пишет друг без ссылки, а напрямую не соединиться, ваше приложение само выписывает ему временный пропуск, и разговор идёт через ваш сервер. Пропуск действует не больше двух суток, раздавать свои стримы по нему нельзя, а сменить пароль ссылки — значит отменить и пропуска. Нужны P2Call 0.17 у обоих и сервер 0.3.

Не выйдет это в двух случаях:

- **Обе сети мобильные** и хотя бы в одной нет IPv6. Так бывает, если сервер — телефон без Wi-Fi.
- **Сеть не пропускает UDP.** Так делают некоторые рабочие сети.

Тогда включите «Открыть порты на роутере» или поставьте сервер на VPS.

В личных разговорах P2Call по-прежнему соединяется напрямую. Через сервер идут стримы в голосовых каналах и то, что напрямую не вышло.

## Настройки

- **Лимит трафика.** Пригодится на VPS с платным трафиком. Когда лимит выйдет, сервер перестанет принимать соединения до следующего месяца.
- **Имя сервера.** Если у вас есть своё имя, впишите его, и оно попадёт в ссылки.
- **Порты.** По умолчанию UDP 3478 и 49160–49400, а через роутер открываются только первые 40 из диапазона.

Настройки лежат в `/var/lib/p2call-media` (Linux), `%AppData%\P2Call Media` (Windows) или внутри приложения (Android). В файле есть пароли ссылок, поэтому читать его может только владелец.

## Безопасность

Коротко: панель видна только на самом сервере, пройти через него в домашнюю сеть нельзя, стримы и разговоры он не расшифровывает. Подробно — в [SECURITY.md](SECURITY.md), устройство протокола — в [PROTOCOL.md](PROTOCOL.md).

## Сборка

Нужен Go 1.26 или новее.

```sh
./build.sh 1.2.3 linux-amd64   # программа
go test ./...                  # проверки
```

Для APK ещё нужны Android SDK и Java 21: соберите `linux-arm64`, `linux-armv7` и `linux-amd64`, затем `android/server.sh` и `cd android && ./gradlew :app:assembleDebug`.

Лицензия — [GPL-3.0](LICENSE).

## English

Your own media server for [P2Call](https://github.com/BooperFlow/P2Call): a computer, a VPS, a Raspberry Pi or an old phone that hands streams out to viewers and carries calls that cannot connect directly.

- **Android 8+:** install [`P2Call-Media.apk`](https://github.com/BooperFlow/P2Call-Media/releases/latest/download/P2Call-Media.apk), allow background work, copy the link.
- **Windows:** run [`P2Call-Media.exe`](https://github.com/BooperFlow/P2Call-Media/releases/latest/download/P2Call-Media.exe). It can run the server on this computer or install it on another one over SSH.
- **Linux, VPS, Raspberry Pi:**

  ```sh
  curl -fsSL https://github.com/BooperFlow/P2Call-Media/releases/latest/download/install.sh | sudo sh -s en
  ```

  Then `sudo p2call-media` opens the menu.

Paste the link into P2Call: Settings → Accounts → your base → Media server.

The streamer sends the server one copy and the server hands it to every viewer. Media is end-to-end encrypted and the server has no keys. At home no open ports are needed: the server makes its way to everyone you let in. This works from mobile networks too, for streams, calls, messages and files alike, unless both sides are on mobile networks without IPv6. Private calls stay direct whenever they can. Streams through the server and following address changes need P2Call 0.15 or newer, reaching the server from mobile networks needs 0.16.

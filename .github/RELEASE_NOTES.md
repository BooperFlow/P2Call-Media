Первый выпуск: свой медиасервер для P2Call в несколько кликов.

- **Телефон с Android:** `P2Call-Media.apk`. Работает в фоне, есть переключатель и плитка в шторке.
- **Windows:** `P2Call-Media.exe`. Включает сервер на этом компьютере или ставит его на другой по SSH.
- **Linux, VPS, Raspberry Pi:**

  ```sh
  curl -fsSL https://github.com/BooperFlow/P2Call-Media/releases/latest/download/install.sh | sudo sh -s ru
  ```

Раздача стримов одной копией, работа дома без открытых портов и смена адреса требуют P2Call 0.15 или новее. Звонки через сервер работают и в прежних версиях.

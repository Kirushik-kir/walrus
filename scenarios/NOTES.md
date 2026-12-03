# Заметки по сценариям: lock-contention, max-connections-exhausted, orphaned-replication-slot

Файл не загружается как сценарий: `scenario.LoadDir` берёт только `*.yaml`/`*.yml`.

## 1. lock-contention: почему долгая транзакция запускается через shell

### Проблема с `Step.Type=sql`

`RunStep` для `type: sql` вызывает `docker.Client.QueryValue`, а тот делает
один `pools.Query(ctx, query)` и сразу закрывает rows. Соединение возвращается
в пул, а транзакция, начатая этим же запросом, завершается вместе с ним:
`BEGIN; UPDATE ...;` без `COMMIT` откатится, row lock снимется.

Запрос `BEGIN; UPDATE ...; SELECT pg_sleep(600);` формально удержит транзакцию,
но:

* `RunStep` не имеет собственного таймаута: inject зависнет на 600 секунд
  (отменить можно только Ctrl+C);
* после возврата из `pg_sleep` соединение всё равно закроется и транзакция
  откатится, то есть к моменту старта detect блокировки уже не будет.

Новый `Step.Type` под это не добавлялся: по условию задачи его нельзя вводить
без согласования с архитектором.

### Текущее решение

Inject запускает psql в фоне внутри контейнера:

```sh
PGPAPPNAME=walrus_lock_demo_holder nohup psql -U postgres -d postgres \
  -c "BEGIN; UPDATE walrus_lock_demo SET value = value + 1 WHERE id = 1; SELECT pg_sleep(600);" \
  >/tmp/walrus_lock_holder.log 2>&1 &
```

`psql` живёт отдельным процессом после выхода `sh`, соединение не закрывается,
транзакция остаётся открытой. Вторая фоновая сессия пытается обновить ту же
строку и встаёт в ожидание. `sleep 1` в конце шага гарантирует, что держатель
успел взять блокировку до старта ожидающего.

Это не меняет `internal/scenario` и `internal/engine`.

### Открытый вопрос архитектору

Нужен ли в DSL первоклассный примитив для долгоживущей сессии? Варианты:

1. `Step.Type=session` / `Step.Type=script` с явным жизненным циклом
   (`start`/`stop`) и хранением handle между inject и resolve.
2. Разрешить `type: sql` с флагом «не закрывать соединение», но тогда движку
   нужен менеджер сессий и таймаут на шаг.
3. Оставить shell-обход как официальный приём и описать его в
   `scenarios/README.md`.

Пока выбран вариант 3: он работает на текущем движке и не расширяет контракт
`Executor` вслепую. Минус - зависимость от `psql` и фоновых процессов внутри
контейнера; при будущем отказе от psql в пользу только pgx приём придётся
пересмотреть.

### Почему detect ищет `granted=false` через relation-lock сессии

На живом стенде ожидание row lock выглядит так:

* у держателя - `locktype=transactionid`, `granted=true`;
* у ожидающего - `locktype=transactionid`, `granted=false`, `relation=NULL`;
* при этом ожидающий уже держит `relation`-локи (`RowExclusiveLock`) на
  `walrus_lock_demo`.

Поэтому нельзя просто фильтровать `pg_locks.relation = 'walrus_lock_demo'::regclass`
и `granted=false`: у ожидающего relation-локи как раз `granted=true`.
Детектор считает невыданные локи сессий, у которых есть выданный relation-lock
на демо-таблицу. Это проверено: возвращает `1` при инъекции и `0` после
удаления держателя.

## 2. max-connections-exhausted: что выяснилось на живом стенде

### `ALTER SYSTEM` не работает: Patroni перекрывает параметр

`patronictl.yml` содержит `bootstrap.dcs.parameters.max_connections: 100`.
Bootstrap переносит это в DCS, и Patroni запускает PostgreSQL с аргументом
`--max_connections=100`. В `pg_settings`:

```
setting = 100, source = command line, pending_restart = f
```

`ALTER SYSTEM SET max_connections = 5` пишет `postgresql.auto.conf`, но
командная строка имеет приоритет, поэтому действующее значение не меняется
и `pending_restart` остаётся `false`.

Рабочий путь - изменить параметр в DCS:

```sh
patronictl edit-config walrus -p max_connections=25 --force
```

`patronictl` доступен по имени; конфиг подхватывается из
`PATRONICTL_CONFIG_FILE=/etc/patroni/patroni.yml`, поэтому `-c` не нужен.

После этого Patroni на очередном цикле (`loop_wait=10s`) видит расхождение и
выставляет `pending_restart=true`. Только тогда `patronictl restart` применит
новое значение. Если перезапустить сразу после `edit-config`, Patroni ещё
держит старую конфигурацию - это проверено, значение остаётся 100.

### Почему 25, а не 5

Patroni валидирует параметры из DCS: `max_connections` имеет
`IntValidator(min=25)`. Значение 5 отклоняется с записью в лог:

```
WARNING postgresql parameter max_connections=5 failed validation, defaulting to 100
```

Поэтому сценарий использует минимально допустимое 25. Первый шаг
`ALTER SYSTEM SET max_connections = 25` оставлен намеренно: это ловушка,
которую учащийся видит в inject, а hints объясняют, почему она не сработала.

### Detect: реальное исчерпание, а не смена конфига

Вариант «проверить `current_setting('max_connections') = 25`» срабатывал бы
сразу после рестарта, ещё до нагрузки, и не демонстрировал бы симптом.
Выбран вариант с реальным исчерпанием:

* `superuser_reserved_connections=3`, поэтому обычным ролям доступно
  `max_connections - 3 = 22` слота;
* в эти 22 слота входят и walsender'ы двух реплик, поэтому `walrus_admin`
  получает 20 соединений, а остальные попытки падают с
  `FATAL: remaining connection slots are reserved for roles with the SUPERUSER attribute`;
* детектор считает занятые слоты не-superuser ролями (`client backend` +
  `walsender`) и сравнивает с той же формулой.

Проверено: при 25/3 и 30 попытках нагрузка даёт ровно 22 занятых обычных слота,
детектор возвращает `true`, а новая `walrus_admin`-сессия получает FATAL.
`postgres` при этом подключается через зарезервированные слоты - поэтому CLI
и Patroni сохраняют доступ к primary.

Один залповый старт 30 psql ненадёжен: во время шторма транзитные соединения
занимают слоты, часть попыток получает FATAL, а после их выхода один слот
остаётся свободным (наблюдалось 19 `walrus_admin` + 2 walsender = 21 из 22).
Поэтому inject делает две волны с паузой 3 секунды: вторая заполняет остаток.
Альтернатива - считать свободные слоты и добивать по одному, но тогда
счётный psql сам занимает superuser-слот в момент подключения новой сессии.

### Рестарт и транспортные ошибки

`patronictl restart` рвёт все соединения к primary на несколько секунд.
Это безопасно для detect: `engine.checkOnce` логирует ошибки `Resolve`/`Check`
и продолжает поллинг, не считая их фатальными. `poll_interval: 3s` уменьшает
число транзитных ошибок, но корректность обеспечивает именно логика движка.
Inject завершает рестарт до старта detect, поэтому основной риск - не рестарт,
а гонка с переподключением walsender'ов; перед нагрузкой стоит `sleep 3`.

Отдельная гонка обнаружена в inject: движок резолвит `target: primary` ПЕРЕД
каждым шагом. Если сделать рестарт отдельным шагом, следующий шаг резолвит
primary в момент, когда PostgreSQL ещё поднимается: `pg_is_in_recovery()` не
отвечает, и движок падает с `primary not found`. Поэтому рестарт, ожидание
готовности и нагрузка объединены в один shell-шаг: target резолвится до
рестарта, а внутри шага мы ждём `pg_is_in_recovery() = false`.

### Resolve

Порядок важен: сначала завершаются фоновые `walrus_conn_flood`, затем
`ALTER SYSTEM RESET`, затем DCS возвращается к 100 и делается рестарт.
Без снятия нагрузки новая psql-сессия для проверки `pending_restart` не смогла
бы подключиться: все три superuser-слота заняты Patroni и пулом движка.

## 3. orphaned-replication-slot: почему детектор про конкретный слот

На стенде `use_slots: true`, поэтому Patroni держит физические слоты `pg1` и
`pg3`. При кратком отключении реплики её слот становится `active=false` -
детектор `WHERE active = false` дал бы ложное срабатывание. Сценарий создаёт
и проверяет собственный слот `orphaned_slot_demo`, а не любой неактивный.

Создание и удаление идемпотентны через `WHERE NOT EXISTS` / `WHERE EXISTS`:
повторный запуск после прерванной сессии не падает на «already exists» или
«does not exist». `RunStep` для `type=sql` игнорирует `ErrNoRows`, поэтому
пустой результат идемпотентного запроса - не ошибка.

Слот удерживает WAL от переработки, но общий размер `pg_wal` на простаивающем
стенде может не измениться: новых сегментов нет, а уже существующие остаются.
Удержание надёжнее наблюдать по `restart_lsn` и
`pg_wal_lsn_diff(pg_current_wal_lsn(), restart_lsn)`; для роста каталога нужна
WAL-нагрузка. На детектор это не влияет - он проверяет `active = false`.

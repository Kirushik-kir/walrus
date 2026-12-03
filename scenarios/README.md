# Сценарии Walrus: правила написания

Каталог читается `scenario.LoadDir`. Подхватываются только файлы `*.yaml` и
`*.yml`; dotfiles пропускаются. Этот README не матчит фильтр по расширению,
поэтому в список сценариев не попадает.

Не используйте префикс `_`, чтобы спрятать служебный YAML: `_RULES.yaml`
будет загружен и упадёт на валидации, сломав `walrus list` у всех.

## 1. Два пространства имён: контейнер и член кластера

Контейнер - `walrus-pg1`, `walrus-pg2`, `walrus-pg3`.
Член кластера Patroni - `pg1`, `pg2`, `pg3`. Это же значение уходит
в `primary_conninfo` как `application_name`: Patroni подставляет своё поле
`name`, а в provisioning это `${WALRUS_NODE_NAME}`.

Правила:

- в SQL (`WHERE application_name = ...`) - всегда `pgN`;
- в `docker exec`, network-операциях и `Step.Target` с явным именем - всегда `walrus-pgN`.

Почему это важно: `application_name = 'walrus-pg1'` не даёт ошибки, а даёт
ноль строк. Детектор молча не срабатывает никогда - самый дорогой класс бага.

## 2. Маска процесса в pgrep/pkill -f - всегда в скобках

Правильно: `pgrep -f '[w]alreceiver'`.
Неправильно: `pgrep -f walreceiver`.

Инъекция исполняется как `sh -c "<cmd>"`, поэтому сама команда содержит
подстроку `walreceiver`. Без скобок `pgrep -f` находит собственную обёртку
и возвращает её PID. Скобки - классический трюк: шаблон `[w]alreceiver`
матчит строку `walreceiver`, но не матчит сам себя в командной строке.

То же для `pkill`. Правило действует для всех будущих shell-инъекций,
а не только для walreceiver.

## 3. Защита от пустого результата

`pgrep` возвращает exit 1, если процесс не найден, а движок считает
ненулевой код ошибкой шага. Оборачивайте:

    pid=$(pgrep -f '[w]alreceiver');
    if [ -n "$pid" ]; then kill -STOP $pid; else echo 'walreceiver not found'; fi

или короче: `pkill -CONT -f '[w]alreceiver' || echo 'walreceiver not found'`.

## 4. resolve перечисляет все узлы явными именами

`pkill` исполняется внутри одного контейнера - процессов соседних узлов он
не видит. Роль `replica` при повторном резолве может указать на другой узел,
поэтому резолв по роли оставит сломанный процесс остановленным навсегда.

Перечисляйте `walrus-pg1`, `walrus-pg2`, `walrus-pg3` отдельными шагами.
Команда должна быть идемпотентной: на узле без процесса она завершается
через `|| echo`, на работающем `kill -CONT` безвреден.

## 5. target в inject - роль, в resolve - имена

`inject` должен попасть именно в реплику, а роли после failover и reset
меняются - поэтому `target: replica` уместен (движок резолвит на текущий
момент). `resolve` обязан покрыть все узлы, где мог остаться остановленный
процесс, - поэтому явные имена.

## 6. Детектор не должен зависеть от того, какой узел сломали

Если инъекция выбирает "любую реплику", детектор не может целиться в
конкретную: `Target` в `Step` и в `Detect` резолвятся независимо и могут
дать разные узлы. Используйте агрегат на primary:

    SELECT count(*) FROM pg_stat_replication WHERE state = 'streaming' AND ...

## 7. SIGSTOP не рвёт TCP

`state` остаётся `streaming`, потому что walsender не знает об остановке
процесса-получателя. Признак - замерший `reply_time`. Порог сравнения
держите выше `wal_receiver_status_interval` (по умолчанию 10s), иначе
детектор будет дребезжать: в сценарии используется 15s.

## 8. Потолок для freeze-сценариев - 60 секунд

`wal_sender_timeout` (60s) разрывает соединение, и симптом исчезает сам.
Держите `detect.timeout` ≤ 45s. Сценарии длиннее минуты требуют сетевых
инъекций, а не заморозки процесса.

## 9. Recheck зависит от detect.timeout

CLI вычисляет таймаут "проверки перед solved" как
`max(detect.timeout, detect.poll_interval*5)`. Сценарий без `timeout`
и с большим `poll_interval` получит длинную проверку - это ожидаемо,
но неочевидно.

## 10. Долгоживущая транзакция: shell + фоновый psql

`Step.Type=sql` выполняет один запрос через `QueryValue` и возвращает
соединение в пул - транзакция без `COMMIT` откатится. `pg_sleep(600)` внутри
sql-шага, наоборот, повесит inject на 10 минут. Для сценариев с удержанием
блокировки запускайте psql в фоне из `type: shell` и давайте шагу завершиться:

    PGAPPNAME=walrus_lock_demo_holder nohup psql -U postgres -d postgres \
      -c "BEGIN; UPDATE ...; SELECT pg_sleep(600);" \
      >/tmp/walrus_lock_holder.log 2>&1 &
    sleep 1

Почему не добавляем новый `Step.Type` без согласования - см. `NOTES.md`.

## 11. Параметрами управляет Patroni, а не ALTER SYSTEM

`max_connections` и другие параметры из `bootstrap.dcs.parameters` Patroni
передаёт в PostgreSQL через командную строку. Поэтому `ALTER SYSTEM` пишет
`postgresql.auto.conf`, но действующее значение не меняется
(`pg_settings.source = 'command line'`). Меняйте значение в DCS:

    patronictl edit-config walrus -p max_connections=25 --force

`patronictl` уже лежит в `PATH` контейнера, а путь к конфигу Patroni задан
через `PATRONICTL_CONFIG_FILE=/etc/patroni/patroni.yml` — явный `-c` не нужен.

и ждите `pending_restart=true` перед рестартом: Patroni подхватывает DCS
раз в `loop_wait` (10s). Отдельная ловушка - `target: primary` резолвится
перед каждым шагом; шаг сразу после рестарта может не найти primary, пока
PostgreSQL поднимается. Объединяйте рестарт и зависящие от него действия
в один shell-шаг и ждите `pg_is_in_recovery() = false` внутри него.

`max_connections` ниже 25 Patroni отклоняет (`IntValidator(min=25)`) и
откатывается на 100. Минимальное допустимое значение на этом стенде - 25.

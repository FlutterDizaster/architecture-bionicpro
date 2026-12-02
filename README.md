# BionicPRO

Проектная работа спринта 9. Исходный репозиторий курса на GitHub сейчас недоступен, поэтому шаблон взят с зеркала
practicum.gitlab.yandexcloud.net/Yandex-Practicum/architecture-bionicpro, история коммитов та же.

## Запуск

```bash
cp .env.example .env
# в .env вписать SESSION_KEY (openssl rand -base64 32) и ключи приложения Яндекс ID
docker compose up -d --build
```

Фронтенд: http://localhost:3000, Keycloak: http://localhost:8080 (admin / admin), Airflow: http://localhost:8081 (admin / admin),
ClickHouse: http://localhost:8123 (reports / reports), CDN: http://localhost:8090.
При первом входе Keycloak попросит настроить OTP в Google Authenticator или FreeOTP и подтвердить доступ к данным.
Пользователи realm: `prothetic1`..`prothetic3`, `user1`, `user2`, `admin1`. Пользователи представительства лежат в LDAP:
`john.doe`, `jane.smith`, `alex.johnson`. Пароли в `keycloak/realm-export.json` и `ldap/config.ldif`.

## Задание 1. Безопасность

Схема: `docs/task1-security-c4.drawio`.

Фронтенд больше не ходит в Keycloak и не видит токенов. Вход и сессии держит новый сервис `bionicpro-auth` на Go.
Он работает как BFF: на `/auth/login` генерирует state и code_verifier и отправляет браузер в Keycloak
с code_challenge (S256), на `/auth/callback` меняет код на токены. Токены остаются у него: access_token лежит
в памяти, refresh_token тоже в памяти, но зашифрованный AES-GCM ключом из `SESSION_KEY`. Браузер получает только
cookie `bionicpro_session` с флагами HttpOnly, Secure и SameSite=Lax.

Access_token живёт 2 минуты, сессия 30 минут. Если access_token истёк, `bionicpro-auth` сам обновляет его по
refresh_token. На каждом запросе к защищённому ресурсу (`/auth/me`, `/api/*`) он выдаёт новый session id,
а старый перестаёт работать, это защита от session fixation. Запросы `/api/*` он проксирует в API с access_token
в заголовке Authorization. Фронтенд ходит на `/auth` и `/api` через свой nginx, с того же origin, поэтому CORS не нужен.

PKCE теперь делает `bionicpro-auth`, а не фронтенд. Публичный клиент `reports-frontend` я удалил, вместо него
конфиденциальный клиент `bionicpro-auth` с обязательным `pkce.code.challenge.method=S256`. Direct Access Grants
выключены. В токен попадают только роли `user`, `prothetic_user` и `administrator`.

Сессии лежат в памяти одного экземпляра. Для нескольких экземпляров их нужно вынести в Redis, тогда refresh_token
там тоже хранится зашифрованным.

LDAP представительства подключён к Keycloak через User Federation. Импорт пользователей выключен: Keycloak
проверяет пароль и роли в LDAP при каждом входе и не копирует к себе ФИО и email граждан другой страны. Так данные
остаются там, где их требует хранить местный закон. Роли берутся из групп LDAP мапером `role-ldap-mapper`
(группа `prothetic_user` соответствует роли `prothetic_user`). Для других стран схема такая же: свой IdP или LDAP
в стране и маппинг ролей на роли realm.

MFA: обязательное действие CONFIGURE_TOTP включено по умолчанию и проставлено всем пользователям realm. После
настройки Keycloak спрашивает код на каждом входе.

Яндекс ID подключён через Identity Brokering. Keycloak поднят с 21.1 до 26.4: Яндекс ID работает по OAuth 2.0
и не отдаёт id_token, а в Keycloak 21 есть только OIDC-брокер. В 26.4 появился общий OAuth 2.0 брокер, он берёт
профиль из `login.yandex.ru/info`. Профиль (логин, имя, email) сохраняется в базе Keycloak, пользователю
выдаётся роль `prothetic_user`. После входа Keycloak показывает экран согласия на передачу профиля и ролей
BionicPRO, выданные согласия видны и отзываются в личном кабинете Keycloak. Ключи приложения Яндекса лежат
только в `.env`.

Итоговый realm после настройки: `keycloak/keycloak-results-export.json`.

На стенде секреты лежат в `.env`. В целевой схеме их место в хранилище секретов (Vault или Lockbox), оно есть на
диаграмме.

## Задание 2. Сервис отчётов

Схема: `docs/task2-reports-c4.drawio`, на ней же S3 и CDN из задания 3.

Источники два: CRM DB (`crm/init.sql`, клиенты и их протезы) и база телеметрии (`telemetry/init.sql`, сырые данные
с чипов). Для стенда телеметрия заполняется за последние три недели. Клиента с учётной записью в Keycloak связывает
поле `sso_username`.

DAG `airflow/dags/reports_mart.py` запускается раз в сутки в 01:00. Он берёт закрытые дни после `processed_until`,
считает по каждому протезу за день число движений, средний и p95 отклик, минимальный заряд и ошибки, добавляет
клиента и модель из CRM и пишет в ClickHouse. Если прогон упал, следующий доберёт пропущенные дни сам.

Витрина `reports.user_prosthesis_daily` (`clickhouse/init/01-reports.sql`): одна строка на протез за день,
ReplacingMergeTree с `ORDER BY (username, day, prosthesis_id)` и партициями по месяцам. Отчёт одного пользователя
читается узким диапазоном по первичному ключу, считать на лету ничего не нужно. Повторная загрузка того же дня
заменяет строки, а не дублирует их. В `reports.etl_progress` лежит дата, до которой витрина собрана.

API `reports-api` на Go отвечает на `GET /reports?from=&to=`. Запрос приходит через `bionicpro-auth`, сервис
проверяет подпись токена по JWKS Keycloak, issuer, аудиторию `reports-api` и роль `prothetic_user`. Пользователя
берёт только из `preferred_username` в токене, поэтому чужой отчёт запросить нельзя. Без сессии ответ 401,
без роли 403. Конец периода не позже `processed_until`: если попросить данные, которых ещё нет в OLAP, отчёт
обрежется, и в ответе будет пометка об этом. По умолчанию отдаются последние 30 обработанных дней.


Запустить DAG сразу, не дожидаясь ночи: `docker compose exec airflow airflow dags trigger reports_mart`.

## Задание 3. Отчёты в S3 и CDN

Образ MinIO из Docker Hub больше не раздаётся, поэтому в роли S3 SeaweedFS: S3 API, один контейнер, ключи в
`s3/s3.json`. Снаружи S3 не опубликован, файлы отдаёт только CDN.

API больше не собирает отчёт на каждый запрос. Сначала он считает ключ отчёта и смотрит, есть ли такой объект в S3.
Если есть, сразу отдаёт ссылку на CDN, в ClickHouse не ходит. Если нет, собирает отчёт из витрины, кладёт в S3
и отдаёт ссылку. Ответ API: `url`, период, `processed_until` и `cached`. Фронтенд переходит по ссылке, файл
скачивается с заголовком Content-Disposition.

Структура ключей: `reports/<hmac(username)>/<processed_until>/<from>_<to>.json`. HMAC вместо логина нужен, чтобы
адрес нельзя было подобрать и логин не светился в ссылке. `processed_until` в пути работает как версия: пока ETL
не обработал новый день, все запросы того же периода попадают в один объект, а после прогона у отчёта новый адрес.
Поэтому кеш CDN сбрасывать не нужно, старые копии просто перестают запрашиваться. В кеше Nginx они живут до 7 дней
без обращений, в S3 их удаляет lifecycle-правило через 30 дней.

CDN эмулирует Nginx (`nginx/nginx-cdn.conf`, сервис `cdn` в docker-compose): reverse proxy к S3 с `proxy_cache`,
кеш 7 дней, `proxy_cache_lock`, чтобы одновременные промахи не били в S3, заголовок `X-Cache-Status`. Пропускает
только GET и HEAD, листинг бакета закрыт. Ссылка работает без cookie, так что на неё распространяется правило
«знаешь адрес, можешь скачать». Для отчётов с медицинскими данными в проде я бы раздавал их через подписанные ссылки
с коротким сроком.

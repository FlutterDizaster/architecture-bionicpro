# BionicPRO

Проектная работа спринта 9. Исходный репозиторий курса на GitHub сейчас недоступен, поэтому шаблон взят с зеркала
practicum.gitlab.yandexcloud.net/Yandex-Practicum/architecture-bionicpro, история коммитов та же.

## Запуск

```bash
cp .env.example .env
# в .env вписать SESSION_KEY (openssl rand -base64 32) и ключи приложения Яндекс ID
docker compose up -d --build
```

Фронтенд: http://localhost:3000, Keycloak: http://localhost:8080 (admin / admin).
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

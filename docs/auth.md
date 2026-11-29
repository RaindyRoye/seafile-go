# 认证：本地注册、LDAP、SAML 2.0

三种入口最终都落到同一张本地 `users` 表、同一个 `seafile_token` 会话。网页会话和官方客户端的 `/api2/auth-token/` 共用 `internal/authn`，不会出现“网页能登、客户端不能登”的分叉。

## 本地注册

默认关闭，启动时显式开启：

```bash
seafile-server serve ... --registration
# 或
SEAFILE_ENABLE_SIGNUP=true seafile-server serve ...
```

- `GET /api/v1/server-info` 的 `registration` 字段会让登录页显示「注册本地账号」。
- `POST /api/v1/auth/register`，JSON：`{"email":"...","password":"...","name":"..."}`。
- 注册成功直接返回 token 并写入 HttpOnly cookie；新账号是普通用户，不会自动成为管理员。
- 密码规则复用 `internal/auth`：至少 8 位，不能是纯数字；邮箱必须合法。
- 公开部署时建议只在需要时开启，或放在反向代理的访问控制后面。

## LDAP

LDAP 是“本地密码优先、LDAP 兜底”的混合模式。LDAP 用户第一次登录时自动建本地账号，密码字段留空；之后仓库、共享、群组都按同一个本地 user id 工作。

```bash
seafile-server serve ... \
  --ldap-url ldaps://ldap.example.com:636 \
  --ldap-bind-dn 'cn=seafile,ou=svc,dc=example,dc=com' \
  --ldap-bind-password '***' \
  --ldap-base-dn 'ou=people,dc=example,dc=com' \
  --ldap-user-filter '(uid=%s)' \
  --ldap-email-attr mail \
  --ldap-name-attr displayName
```

也支持不需要搜索、直接按 DN 绑定的目录：

```bash
--ldap-url ldap://ldap.example.com:389 \
--ldap-user-dn-template 'uid=%s,ou=people,dc=example,dc=com' \
--ldap-email-domain example.com
```

相关环境变量：`SEAFILE_LDAP_URL`、`SEAFILE_LDAP_BIND_DN`、`SEAFILE_LDAP_BIND_PASSWORD`、`SEAFILE_LDAP_BASE_DN`、`SEAFILE_LDAP_USER_FILTER`、`SEAFILE_LDAP_USER_DN_TEMPLATE`、`SEAFILE_LDAP_EMAIL_ATTR`、`SEAFILE_LDAP_NAME_ATTR`、`SEAFILE_LDAP_EMAIL_DOMAIN`、`SEAFILE_LDAP_STARTTLS`、`SEAFILE_LDAP_INSECURE_TLS`、`SEAFILE_LDAP_AUTO_CREATE`。

行为：

1. 先按本地 bcrypt/旧官方哈希校验；命中即登录，旧哈希会就地升级为 bcrypt。
2. 本地没有该账号或密码为空时，连接 LDAP：服务账号 bind → 按过滤器搜索唯一用户 → 用该用户 DN + 输入密码再 bind。
3. bind 成功且 `LDAP_AUTO_CREATE=true`（默认）时建本地账号；关闭后只允许已存在的本地账号登录。
4. 网页登录与 `/api2/auth-token/` 使用同一套逻辑，官方桌面/CLI 客户端可以直接用 LDAP 账号。

安全边界：LDAP 密码只用于 bind，不落库；搜索过滤器中的用户名会经过 RFC4515 转义；LDAPS 或 StartTLS 由配置决定；`INSECURE_TLS` 只用于自签测试目录。

## SAML 2.0

服务端是 SAML Service Provider（SP），IdP 负责登录页。配置后登录页出现「SAML 单点登录」。

```bash
seafile-server serve ... \
  --saml-root-url https://files.example.com:8443 \
  --saml-idp-metadata-url https://idp.example.com/metadata \
  --saml-email-attr email \
  --saml-name-attr displayName
```

- `--saml-root-url` 必须是浏览器能访问的公网 scheme+host，ACS 固定为 `<root>/saml/acs`，metadata 为 `<root>/saml/metadata`。
- IdP metadata 可以用 URL 拉取，也可以落成本地文件：`--saml-idp-metadata-xml /path/idp-metadata.xml`。
- SP 签名密钥默认首次启动时生成在数据目录：`saml-sp-key.pem` / `saml-sp-cert.pem`；生产环境可用 `--saml-key`、`--saml-cert` 指定已有证书。
- 在 IdP 侧登记 SP：直接导入 `<root>/saml/metadata`，或手工填 ACS `<root>/saml/acs`、EntityID `<root>/saml/metadata`。
- 断言中的邮箱属性默认 `email`，姓名默认 `displayName`；找不到邮箱时回退到 NameID（仅当 NameID 是邮箱格式）。
- `--saml-auto-create` 默认开启：首次 SSO 自动建本地账号；关闭后只允许已存在的本地账号。
- 处理完断言后写入与密码登录相同的 HttpOnly `seafile_token` cookie，然后 302 回 `/seafile/`；网页刷新即可进入，不需要把 token 放到 URL 里。
- `GET /saml/metadata`、`GET /saml/login`、`POST /saml/acs` 由 `github.com/crewjam/saml/samlsp` 处理签名校验、RelayState、重放保护和证书轮换。

环境变量：`SEAFILE_SAML_ROOT_URL`、`SEAFILE_SAML_IDP_METADATA_URL`、`SEAFILE_SAML_IDP_METADATA_XML`、`SEAFILE_SAML_ENTITY_ID`、`SEAFILE_SAML_KEY`、`SEAFILE_SAML_CERT`、`SEAFILE_SAML_EMAIL_ATTR`、`SEAFILE_SAML_NAME_ATTR`、`SEAFILE_SAML_AUTO_CREATE`。

## 反向代理

SAML 的 ACS 是 IdP 发起的跨站 POST，nginx 必须把 `/saml/` 原样转到 Go 服务端，并且不能改写 POST body：

```nginx
location ^~ /saml/ {
    proxy_pass http://127.0.0.1:18082;
    proxy_request_buffering off;
    proxy_set_header Host $http_host;
    proxy_set_header X-Forwarded-Proto https;
}
```

## 已验证范围

- 本地注册：网页表单、`/api/v1/auth/register`、注册后 `/api2/auth-token/` 登录、cookie 会话、开关关闭时返回 403。
- LDAP：统一认证服务、自动开户、网页与 `/api2` 两个入口、配置校验；真实目录联调需要部署方提供 LDAP 地址与测试账号。
- SAML：完整链路已用真实签名断言跑通——SP metadata 注册到 IdP、`/saml/login` 302、IdP 用户名密码登录、签名 Assertion 到 `/saml/acs`、自动开户、`seafile_token` cookie、`/api/v1/auth/session` 识别用户；同时覆盖属性名大小写和 NameID 回退。

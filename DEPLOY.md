# 部署手册：checkin.suseoaa.com

这份文档说明如何把 SUSE 定时打卡部署到一台 Linux 服务器，对外地址为 `https://checkin.suseoaa.com`，登录接入 `suseoaa.com` 的 OIDC 授权码流程。环境变量、API 与数据结构的完整说明见 [README.md](README.md)，这里只保留上线会用到的步骤。

链路：

```text
浏览器
  │ HTTPS
  ▼
Nginx（TLS，checkin.suseoaa.com）
  │ http://127.0.0.1:8099
  ▼
suse-checkin（单个二进制，内嵌前端，数据在 /var/lib/suse-checkin）
  ├─ 登录 / 校验 token → https://suseoaa.com（OIDC 与 /v2/auth/*）
  └─ 打卡            → uias.suse.edu.cn / qfhy.suse.edu.cn
```

## 0. 前置条件

- **系统**：Linux x86_64 或 arm64，glibc 2.27+（Debian 11、Ubuntu 20.04+ 等）。GoCaptcha 依赖 glibc，**不支持 Alpine / musl**。
- **域名**：`checkin.suseoaa.com` 的 A/AAAA 记录指向服务器，80 和 443 端口放行。OAA 的授权登录页、Cookie 都在 HTTPS 下，打卡站也必须是 HTTPS。
- **网络**：服务器能访问
  - `https://suseoaa.com`（OIDC 与账号接口）
  - `https://uias.suse.edu.cn`、`https://qfhy.suse.edu.cn`（真实打卡；校外通常需要学校 VPN 或校内出口）
- **OAA 应用**：在 OAA 后台已创建（或核对）应用，参数如下：

  | 字段 | 值 |
  |---|---|
  | `name` | `suse 自动打卡`（任意可读名称） |
  | `client_id` | `suse_checkin` |
  | `redirect_uris` | `https://checkin.suseoaa.com/api/auth/oidc/callback` |
  | `scope` | `openid profile email level` |

  应用由管理员账号（role level ≥ 80）通过 OAA 后台或 `POST https://suseoaa.com/v2/app/create` 创建，`client_secret`（`oaa_sec_` 开头）只在创建或重置时显示一次。

- **构建环境**（在服务器上编译时需要）：Go 1.27.3+，`CGO_ENABLED=0`，不需要 gcc。

核对 OAA 应用是否就绪（scope 里应包含 `level`）：

```bash
curl -s 'https://suseoaa.com/v2/oauth/client/public?client_id=suse_checkin' | jq '.data.scopes[].key'
# 期望输出：openid / profile / email / level
```

## 1. 构建二进制

本地或 CI 构建（推荐，产物在 `dist/`）：

```bash
make release VERSION=v0.4.0
# dist/suse-checkin_v0.4.0_linux_amd64
# dist/suse-checkin_v0.4.0_linux_arm64
# dist/suse-checkin_v0.4.0_darwin_arm64
# dist/sha256sums.txt
```

也可以直接在服务器上用源码构建：

```bash
make build VERSION=v0.4.0
# 生成 ./suse-checkin，版本号会写进 /api/healthz 的 version 字段
```

上传到服务器（按实际架构选择文件）：

```bash
scp dist/suse-checkin_v0.4.0_linux_amd64 root@<服务器>:/tmp/
```

## 2. 系统用户、目录与二进制

在服务器上执行：

```bash
# 专用系统用户（无登录 shell）
useradd --system --home-dir /var/lib/suse-checkin --shell /usr/sbin/nologin suse-checkin

# 数据目录（0700）与二进制目录
install -d -o suse-checkin -g suse-checkin -m 0700 /var/lib/suse-checkin
install -d -m 0755 /opt/suse-checkin

# 安装二进制
install -o root -g root -m 0755 /tmp/suse-checkin_v0.4.0_linux_amd64 /opt/suse-checkin/suse-checkin
/opt/suse-checkin/suse-checkin -version
```

如果是**从旧版本升级**，把原数据目录里的这些内容复制到 `/var/lib/suse-checkin/`，并保持属主为 `suse-checkin`：

- `state.db`（以及可能存在的 `state.db-wal`、`state.db-shm`）
- `key`（必须保留原文件；丢失后已保存的打卡密码和扫码会话无法解密）
- `captchas/`（可选，验证码留样）
- `state.json`（可选；首次登录会自动把旧数据迁移给第一个登录的 OAA 账号）

```bash
systemctl stop suse-checkin 2>/dev/null || true   # 旧方式部署的话先停旧进程
cp -a /old/data/state.db* /old/data/key /var/lib/suse-checkin/
chown -R suse-checkin:suse-checkin /var/lib/suse-checkin
```

## 3. 环境变量文件

创建 `/etc/suse-checkin.env`（`chmod 600`，只由 root 和 systemd 读取）：

```bash
cat >/etc/suse-checkin.env <<'EOF'
# 只监听本机，由 Nginx 反代
CHECKIN_ADDR=127.0.0.1:8099
CHECKIN_DATA_DIR=/var/lib/suse-checkin
CHECKIN_TZ=Asia/Shanghai

# OAA 后端（同时用于 OIDC 账号密码登录的转发）
CHECKIN_OAA_BASE=https://suseoaa.com

# OIDC 授权码登录
CHECKIN_OIDC_CLIENT_ID=suse_checkin
CHECKIN_OIDC_CLIENT_SECRET=<OAA 应用密钥，oaa_sec_ 开头>
CHECKIN_OIDC_REDIRECT_URL=https://checkin.suseoaa.com/api/auth/oidc/callback
# CHECKIN_OIDC_ISSUER=https://suseoaa.com
# CHECKIN_SESSION_TTL=168h
EOF
chmod 600 /etc/suse-checkin.env
```

要点：

- `CHECKIN_OIDC_CLIENT_ID` 和 `CHECKIN_OIDC_CLIENT_SECRET` 必须同时配置；只配一个服务会拒绝启动；两个都不配则 OIDC 登录关闭，登录页只显示账号密码表单。
- `CHECKIN_OIDC_REDIRECT_URL` 必须和 OAA 后台 `redirect_uris` 里的值逐字一致（协议、域名、路径、末尾不能多 `/`）。显式配置后不依赖反代请求头推导。
- `CHECKIN_OIDC_ISSUER` 默认就是 `https://suseoaa.com`，一般不用写。
- 不泄露密钥：这个文件不进 Git，也不要贴进聊天记录；如已泄露，在 OAA 后台调用 `POST /v2/app/secret/reset` 重置后同步更新这里。

## 4. systemd 服务

创建 `/etc/systemd/system/suse-checkin.service`：

```ini
[Unit]
Description=SUSE Check-in
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
User=suse-checkin
Group=suse-checkin
EnvironmentFile=/etc/suse-checkin.env
ExecStart=/opt/suse-checkin/suse-checkin
Restart=on-failure
RestartSec=3
NoNewPrivileges=true
ProtectSystem=strict
ProtectHome=true
PrivateTmp=true
ReadWritePaths=/var/lib/suse-checkin

[Install]
WantedBy=multi-user.target
```

启动并查看日志：

```bash
systemctl daemon-reload
systemctl enable --now suse-checkin
systemctl status suse-checkin --no-pager
journalctl -u suse-checkin -n 30 --no-pager
```

正常启动会看到这几行（第一次启动会花几秒加载 GoCaptcha 模型，并把 ONNX Runtime 释放到 `/var/lib/suse-checkin/gocaptcha/`）：

```text
suse-checkin v0.4.0
加载 GoCaptcha 模型...
OAA 认证服务: https://suseoaa.com
OIDC 授权码登录已启用: https://suseoaa.com（client_id=suse_checkin，会话 168h0m0s）
服务已启动: http://127.0.0.1:8099（监听 127.0.0.1:8099）
```

如看到 `OIDC 登录未启用（需要同时配置 CHECKIN_OIDC_CLIENT_ID 与 CHECKIN_OIDC_CLIENT_SECRET）`，说明环境变量文件没被读到或漏配。

本机自检：

```bash
curl -s http://127.0.0.1:8099/api/healthz
# {"oidcEnabled":true,"ok":true,"version":"v0.4.0"}
```

## 5. Nginx 与 HTTPS

假设证书放在 `/etc/letsencrypt/live/checkin.suseoaa.com/`（用 certbot、云厂商证书或泛域名证书均可，替换成你的实际路径）：

```nginx
server {
    listen 80;
    listen [::]:80;
    server_name checkin.suseoaa.com;
    return 301 https://$host$request_uri;
}

server {
    listen 443 ssl;
    listen [::]:443 ssl;
    server_name checkin.suseoaa.com;

    ssl_certificate     /etc/letsencrypt/live/checkin.suseoaa.com/fullchain.pem;
    ssl_certificate_key /etc/letsencrypt/live/checkin.suseoaa.com/privkey.pem;

    client_max_body_size 1m;

    location / {
        proxy_pass http://127.0.0.1:8099;
        proxy_http_version 1.1;
        proxy_set_header Host $host;
        proxy_set_header X-Forwarded-Proto $scheme;
        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
        proxy_read_timeout 75s;
    }
}
```

```bash
nginx -t && systemctl reload nginx
```

两个请求头的作用：

- `X-Forwarded-Proto $scheme`：服务端靠它判断浏览器侧是 HTTPS，从而给 OIDC 的 `checkin_session` / state Cookie 加上 `Secure` 标记，并在未设置 `CHECKIN_OIDC_REDIRECT_URL` 时把推导出的回调地址定成 `https://...`。
- `Host $host`：未显式配置 `CHECKIN_OIDC_REDIRECT_URL` 时参与回调地址推导；即使显式配置了也建议保留。

如果前面还有 CDN / 负载均衡，确保它们不缓存 `/api/*` 和 `/`（服务端已经给 `/api/*` 返回 `Cache-Control: no-store`，`/` 返回 `no-cache`），并且把 `X-Forwarded-Proto` 继续透传给 Nginx。

可选加固：站内所有业务数据已经按 OAA `user_id` 隔离，需要更严的访问面时，可在 Nginx 层加 IP 白名单或 basic auth（注意 OIDC 回调路径 `/api/auth/oidc/callback` 也要允许浏览器访问）。

## 6. 上线验收清单

按顺序做一遍，全部通过即可对外：

```bash
# 1) 健康检查（公网，HTTPS）
curl -s https://checkin.suseoaa.com/api/healthz
# 期望：{"oidcEnabled":true,"ok":true,"version":"v0.4.0"}

# 2) 未登录访问受保护接口应为 401
curl -s -o /dev/null -w '%{http_code}\n' https://checkin.suseoaa.com/api/state
# 期望：401

# 3) 登录入口应 302 到 suseoaa.com 授权端点，并带上正确的 redirect_uri 与 scope
curl -sS -o /dev/null -D - https://checkin.suseoaa.com/api/auth/oidc/login | grep -i '^location:'
# 期望：Location: https://suseoaa.com/v2/oauth/authorize?client_id=suse_checkin&redirect_uri=https%3A%2F%2Fcheckin.suseoaa.com%2Fapi%2Fauth%2Foidc%2Fcallback&response_type=code&scope=openid+profile+email+level&state=...
```

浏览器验收：

1. 打开 `https://checkin.suseoaa.com`，登录页应显示主按钮「使用 SUSE OAA 账号登录」，下方是账号密码表单。
2. 点击按钮 → 跳到 `suseoaa.com` 登录（如未登录）→ 登录后自动回到打卡页并进入主面板。
3. 打开开发者工具确认：`checkin_session` Cookie 为 `HttpOnly`、`Secure`、`SameSite=Lax`、`Path=/`、有效期 7 天；URL 里没有 token。
4. 刷新页面仍保持登录；点右上角用户菜单「退出登录」后回到登录页，再刷新仍是登录页，旧的 `checkin_session` 再请求 `/api/state` 返回 401。
5. 添加一个打卡账号（账号密码或微信扫码），设置定时并保存，点「立即运行定时账号」，在「最近运行」展开查看结果；页面上的 24 小时刻度轨应出现橙色定时点。
6. 账号密码登录也试一次（可选）：在下方表单用 OAA 学号/用户名/邮箱和密码登录，退出浏览器本地 token 后登录页恢复最初的 OIDC + 表单布局。
7. 查看日志无报错：`journalctl -u suse-checkin -n 50 --no-pager`。

## 7. 升级、回滚与备份

**升级**（保留数据）：

```bash
# 1) 备份数据（见下方备份命令）
# 2) 上传并替换二进制（先放临时文件再原子替换，避免正在执行的文件被写坏）
install -m 0755 /tmp/suse-checkin_v0.5.0_linux_amd64 /opt/suse-checkin/suse-checkin.new
mv /opt/suse-checkin/suse-checkin.new /opt/suse-checkin/suse-checkin
systemctl restart suse-checkin
curl -s http://127.0.0.1:8099/api/healthz
```

- 启动时自动迁移 SQLite：本次会把 `schemaVersion` 升到 2 并创建 `sessions` 表，原有账号、定时、运行记录不变。
- 旧版 `data/state.json` 的迁移只执行一次：升级后第一个登录（OIDC 或账号密码均可）的 OAA 账号会接手旧数据，之后不再重复导入。
- **回滚**：把上一版二进制换回去并 `systemctl restart` 即可。旧版本不认识 `sessions` 表但不会报错；`checkin_session` Cookie 会失效，用户重新登录即可。

**备份**（建议每天定时，保留至少 7 份）：

```bash
# 停服冷备最稳妥：data 目录里的 key 与 state.db 必须一起备份
systemctl stop suse-checkin
tar -czf /backup/suse-checkin-$(date +%F).tar.gz -C /var/lib suse-checkin
systemctl start suse-checkin
```

或者不停服，用 SQLite 在线备份 `state.db`，再单独复制 `key` 与 `captchas/`：

```bash
sqlite3 /var/lib/suse-checkin/state.db ".backup '/backup/state-$(date +%F).db'"
cp -a /var/lib/suse-checkin/key /backup/key-$(date +%F)
```

恢复时把 `state.db` 和 `key` 放回 `/var/lib/suse-checkin/` 并 `chown -R suse-checkin:suse-checkin`。**不要只备份 `state.db` 而漏掉 `key`**，否则打卡密码和扫码会话都无法解密。

## 8. 排障速查

| 现象 | 原因 | 处理 |
|---|---|---|
| 服务起不来，日志 `CHECKIN_OIDC_CLIENT_ID 与 CHECKIN_OIDC_CLIENT_SECRET 需要同时配置` | 只配了其中一项 | 两项都填，或都去掉（关闭 OIDC） |
| 登录页没有「使用 SUSE OAA 账号登录」 | `/api/healthz` 的 `oidcEnabled=false` | 检查 `/etc/suse-checkin.env` 的 `CLIENT_ID`/`CLIENT_SECRET` 并重启 |
| 授权页提示 `redirect_uri 不合法` | 回调地址与 OAA 后台登记值不逐字一致（多了 `/`、http/https、域名或端口不同） | 让 `CHECKIN_OIDC_REDIRECT_URL` 与 OAA 后台 `redirect_uris` 完全一致；没配该变量时确认 Nginx 传了 `Host` 和 `X-Forwarded-Proto $scheme` |
| 回调后回到登录页，地址带 `/?auth_error=...` | 见下表 | 按 code 处理后重新点登录 |
| 登录成功后立刻掉登录 / 刷新就掉 | Cookie 带了 `Secure` 但站点不是 HTTPS，或反代没传 `X-Forwarded-Proto` 导致行为不一致 | 确认浏览器地址是 `https://`；Nginx 加 `proxy_set_header X-Forwarded-Proto $scheme;` |
| `502 Bad Gateway` | 服务没起、端口不一致或监听地址不对 | `systemctl status suse-checkin`；`ss -ltnp \| grep 8099`；核对 `CHECKIN_ADDR` 与 `proxy_pass` |
| 启动报 GoCaptcha 初始化失败 | 系统是 Alpine/musl，或数据目录不可写 | 换 Debian/Ubuntu 等 glibc 2.27+ 系统；检查 `/var/lib/suse-checkin` 属主与权限 |
| 页面提示「OAA 认证服务暂不可用」 | `CHECKIN_OAA_BASE` 不对，或服务器访问不到 OAA | 服务器上 `curl -s https://suseoaa.com/v2/healthz`；核对 `CHECKIN_OAA_BASE` |
| 微信二维码获取失败 / 打卡失败 | 服务器连不上 `uias.suse.edu.cn` / `qfhy.suse.edu.cn` | 在校内网络或挂学校 VPN 的机器上部署；服务器上 `curl -sI https://uias.suse.edu.cn` 验证 |

`auth_error` 对照：

| code | 含义 | 排查 |
|---|---|---|
| `state_invalid` | 授权跳转超过 5 分钟、state Cookie 丢失或 state 不匹配 | Cookie 被拦截；授权页停留过久（重新点登录）；反代域名与访问域名不一致 |
| `denied` | 在 OAA 登录/授权页取消 | 用户主动重试即可 |
| `exchange_failed` | 服务端到 `/v2/oauth/token` 换码失败 | 核对 `CLIENT_ID`/`CLIENT_SECRET`；确认后台登记的 `redirect_uris` 与发出的 `redirect_uri` 逐字一致；查看 `journalctl` 里 `OIDC 登录失败（exchange_failed）` 的具体描述 |
| `token_invalid` | `id_token` 验签或 `iss/aud/exp/iat/sub` 校验失败 | 检查服务器时间（`timedatectl`）；`CHECKIN_OIDC_ISSUER` 是否为 `https://suseoaa.com`；client_id 是否被改过 |
| `profile_invalid` | `sub` 不是数字或 userinfo 的 `sub` 与 `id_token` 不一致 | 检查 `level` 等 scope 是否被后台调整、OAA 侧是否改过用户 ID 生成规则 |
| `userinfo_failed` | 用 `access_token` 调 `/v2/oauth/userinfo` 失败 | 多为 OAA 后端或头像链接生成临时异常，稍后重试；持续失败看 `journalctl` 详细错误 |
| `session_failed` | 会话写入 SQLite 失败 | 检查 `/var/lib/suse-checkin` 权限、磁盘空间、`state.db` 是否被锁 |

日志关键字：`[server] OIDC 登录失败（<code>）: <详情>`、`[server] OIDC 登录成功: user_id=...`、`[server] 构造 OIDC 授权地址失败`、`[server] 删除会话失败`。

## 9. 相关配置速查

| 变量 | 部署值 | 说明 |
|---|---|---|
| `CHECKIN_ADDR` | `127.0.0.1:8099` | 只监听本机，由 Nginx 反代 |
| `CHECKIN_DATA_DIR` | `/var/lib/suse-checkin` | SQLite、`key`、验证码留样、GoCaptcha 缓存 |
| `CHECKIN_OAA_BASE` | `https://suseoaa.com` | OAA 后端地址（账号密码登录转发与 token 校验） |
| `CHECKIN_OIDC_CLIENT_ID` | `suse_checkin` | OAA 应用 ID |
| `CHECKIN_OIDC_CLIENT_SECRET` | `<应用密钥>` | 只从环境变量读取 |
| `CHECKIN_OIDC_REDIRECT_URL` | `https://checkin.suseoaa.com/api/auth/oidc/callback` | 与 OAA 后台登记值逐字一致 |
| `CHECKIN_OIDC_ISSUER` | `https://suseoaa.com`（默认） | 发现文档与 issuer 校验 |
| `CHECKIN_SESSION_TTL` | `168h`（默认，1h–720h） | OIDC 会话有效期 |
| `CHECKIN_TIMEOUT` | `25s`（默认） | 单次上游 HTTP 超时 |

更多环境变量（时区、超时）、API 表、数据表结构见 [README.md](README.md)。

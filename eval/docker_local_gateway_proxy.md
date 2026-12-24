# 将宿主机 `http://127.0.0.1:8790/v1` 反向代理到 Docker 容器操作指南

## 背景与关键坑点

在 Docker（如 Harbor / SWE-sweep）中访问宿主机仅监听 `127.0.0.1:8790` 的本地 LLM 网关，必须同时解决 4 个问题：

1. **网络隔离**：容器内的 `127.0.0.1` 指向容器自身，需通过宿主机 Docker 网桥 IP（通常为 `172.17.0.1`）访问。
2. **企业代理劫持**：容器若继承了 `HTTP_PROXY`，且 `172.17.0.1` 不在 `no_proxy` 中，请求会被发往外部代理并报 `connection reset by peer`。
3. **Host 头校验**：本地 8790 网关通常限制 `Host` 必须为本地地址（`127.0.0.1:8790` / `localhost:8790`），四层 TCP 转发（如 `socat`）会触发 `403 Forbidden: Host must be a local address.`，必须用 **七层 HTTP 反向代理** 改写 `Host` 头并关闭 SSE 缓冲。
4. **宿主机防火墙**：宿主机 `iptables INPUT` 链默认可能丢弃来自 Docker 网桥（`172.16.0.0/12`）的入站包，导致容器连接超时。

## 操作步骤

### 1. 确认宿主机 Docker 网桥 IP

```bash
ip -4 addr show | grep -E 'docker0|br-|inet 172\.'
docker network inspect bridge --format '{{(index .IPAM.Config 0).Gateway}}'
```

确认输出为 `172.17.0.1`（若不同，将下文所有 `172.17.0.1` 替换为实际网桥 IP）。

### 2. 配置 Docker 客户端 `no_proxy`

编辑宿主机 `~/.docker/config.json`，在 `proxies.default.noProxy` 中加入 `172.17.0.1`（保留原有的 `httpProxy`/`httpsProxy` 配置）：

```json
{
  "proxies": {
    "default": {
      "httpProxy": "http://<your-proxy>:<port>",
      "httpsProxy": "http://<your-proxy>:<port>",
      "noProxy": "172.17.0.1,localhost,127.0.0.1"
    }
  }
}
```

### 3. 启动七层 HTTP 反向代理（改写 `Host` 头 + 支持 SSE）

#### 方案 A：Nginx（推荐，适合多并发及长任务）

使用独立配置文件启动，不需要 `sudo`，也不会修改 `/etc/nginx`：

```bash
cat << 'EOF' > /tmp/nginx-8790.conf
worker_processes auto;
pid /tmp/nginx-8790.pid;
error_log /tmp/nginx-8790-error.log warn;

events {
    worker_connections 1024;
}

http {
    access_log off;
    client_body_temp_path /tmp/nginx-8790-body;
    proxy_temp_path       /tmp/nginx-8790-proxy;
    fastcgi_temp_path     /tmp/nginx-8790-fastcgi;
    uwsgi_temp_path       /tmp/nginx-8790-uwsgi;
    scgi_temp_path        /tmp/nginx-8790-scgi;

    server {
        listen 172.17.0.1:8790;
        client_max_body_size 50m;

        location / {
            proxy_pass http://127.0.0.1:8790;
            proxy_http_version 1.1;
            proxy_set_header Host 127.0.0.1:8790;
            proxy_set_header Connection "";

            # SSE 流式透传必须关闭缓冲
            proxy_buffering off;
            proxy_cache off;
            chunked_transfer_encoding on;

            # 适配高 reasoning_effort 慢首字与长流
            proxy_connect_timeout 30s;
            proxy_read_timeout 600s;
            proxy_send_timeout 600s;
        }
    }
}
EOF

nginx -t -c /tmp/nginx-8790.conf
nginx -c /tmp/nginx-8790.conf
```

停止命令：`nginx -c /tmp/nginx-8790.conf -s stop`

#### 方案 B：Python 标准库脚本（零依赖，适合快速调试）

```bash
cat << 'EOF' > /tmp/proxy_8790.py
import http.client
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

UPSTREAM_HOST = "127.0.0.1"
UPSTREAM_PORT = 8790


class ReusableThreadingHTTPServer(ThreadingHTTPServer):
    allow_reuse_address = True


class ProxyHandler(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def _forward(self):
        length = int(self.headers.get("Content-Length", "0"))
        body = self.rfile.read(length) if length > 0 else None
        headers = {
            k: v
            for k, v in self.headers.items()
            if k.lower()
            not in ("host", "connection", "proxy-connection", "keep-alive", "transfer-encoding")
        }
        headers["Host"] = f"{UPSTREAM_HOST}:{UPSTREAM_PORT}"
        headers["Connection"] = "close"

        conn = http.client.HTTPConnection(UPSTREAM_HOST, UPSTREAM_PORT, timeout=600)
        try:
            conn.request(self.command, self.path, body=body, headers=headers)
            resp = conn.getresponse()
            self.send_response(resp.status, resp.reason)
            for k, v in resp.getheaders():
                if k.lower() in ("transfer-encoding", "connection", "keep-alive", "content-length"):
                    continue
                self.send_header(k, v)
            self.send_header("Transfer-Encoding", "chunked")
            self.send_header("Connection", "close")
            self.end_headers()
            while True:
                chunk = resp.read1(4096)
                if not chunk:
                    break
                self.wfile.write(f"{len(chunk):x}\r\n".encode() + chunk + b"\r\n")
                self.wfile.flush()
            self.wfile.write(b"0\r\n\r\n")
            self.wfile.flush()
            self.close_connection = True
        finally:
            conn.close()

    do_GET = do_POST = do_PUT = do_DELETE = do_PATCH = do_OPTIONS = _forward

    def log_message(self, fmt, *args):
        pass


if __name__ == "__main__":
    ReusableThreadingHTTPServer(("172.17.0.1", 8790), ProxyHandler).serve_forever()
EOF

nohup python3 /tmp/proxy_8790.py > /tmp/proxy_8790.log 2>&1 &
```

### 4. 放行宿主机防火墙

放行整个 Docker 私有网段 `172.16.0.0/12`（同时覆盖 `docker0` 的 `172.17.x.x` 和 Compose 自定义网桥的 `172.18.x.x`）：

```bash
sudo iptables -I INPUT 1 -s 172.16.0.0/12 -p tcp --dport 8790 -j ACCEPT
```

若宿主机使用 `ufw`，可同步执行：

```bash
sudo ufw allow from 172.16.0.0/12 to any port 8790 proto tcp
```

### 5. 分层验证

1. **检查端口监听**（应同时看到 `127.0.0.1:8790` 和 `172.17.0.1:8790`）：
```bash
ss -tlnp | grep 8790
```

2. **从 Docker 容器内直连测试**：
```bash
docker run --rm curlimages/curl -v --noproxy '*' -X POST http://172.17.0.1:8790/v1/responses \
  -H 'Content-Type: application/json' \
  -H 'Accept: text/event-stream' \
  -d '{"model":"deepseek-v4.1-flash-1214","input":[{"type":"message","role":"user","content":"hi"}],"stream":true,"store":false}'
```

看到 `HTTP/1.1 200 OK` 与 `event: response.created` 即表示容器到宿主机 8790 网关全链路打通。

3. **在 Harbor 中使用**：
   - 将 `--ak base_url` 设为 `"http://172.17.0.1:8790/v1"`
   - 加上 `--allow-agent-host 172.17.0.1`

## 常见报错速查

| 报错现象 | 根因 | 排查步骤 |
| :--- | :--- | :--- |
| `dial tcp 127.0.0.1:8790: connect: connection refused` | 容器内访问了自己的 loopback | 改用 `http://172.17.0.1:8790/v1` |
| `read tcp ... -> <proxy_ip>:8118: connection reset by peer` | 容器走了企业 `HTTP_PROXY` | 检查步骤 2 `~/.docker/config.json` 的 `noProxy` |
| `HTTP/1.1 403 Forbidden: Host must be a local address.` | 用了四层转发未改写 `Host` 头 | 改用步骤 3 的 Nginx / Python 七层反代 |
| `connect to 172.17.0.1 port 8790 failed: Operation timed out` | 宿主机防火墙丢弃了容器入站包 | 执行步骤 4 的 `iptables` 放行规则 |

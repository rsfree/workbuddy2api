# 网关共用的反代参数（.inc 后缀不会被宝塔当 vhost 加载）
# 由 workbuddy2api.1task.cn.conf 的各个 location include。
#
# 🔴 全部 proxy_buffering off：该服务以 SSE 流式返回，缓冲会把流式变成
#    "卡住半天然后一次性吐出"。
# 🔴 不设 proxy_request_buffering on：多图会话每轮重发 base64，需要边收边转。

proxy_cache off;

proxy_pass http://127.0.0.1:39017;
proxy_http_version 1.1;

proxy_set_header Host              $host;
proxy_set_header X-Real-IP         $remote_addr;
proxy_set_header X-Forwarded-For   $proxy_add_x_forwarded_for;
proxy_set_header X-Forwarded-Proto $scheme;

proxy_connect_timeout 10s;
proxy_buffering         off;
proxy_request_buffering off;
proxy_read_timeout      3600s;
proxy_send_timeout      3600s;

#!/usr/bin/env bash
# DeepSeek Search/Fetch 适配面黑盒探针（P0/P1/P2/P3/P5 + 可选 P4）。
#
# 用法：
#   BASE=http://127.0.0.1:18090 KEY=你的北向密钥 bash scripts/search_adapter_conformance.sh
#   MOCK=1 ...   # 仅当上游是可注入故障的 mock（查询含 mock401/mock429/mock500 时
#                # 分别返回 401/429/500）才开启 P4 故障注入段
#
# 断言全部走 HTTP + jq，不看实现；任一 FAIL 退出码非 0。
set -uo pipefail

BASE=${BASE:-http://127.0.0.1:18090}
KEY=${KEY:-probe-key}
pass=0; fail=0
ok()   { pass=$((pass+1)); printf 'PASS  %s\n' "$1"; }
bad()  { fail=$((fail+1)); printf 'FAIL  %s  %s\n' "$1" "${2:-}"; }

post() { # path body [extra-header]
  curl -sS -D /tmp/h -o /tmp/b -w '%{http_code}' -X POST "$BASE$1" \
    -H 'Content-Type: application/json' -H "Authorization: Bearer $KEY" \
    ${3:+-H "$3"} -d "$2"
}
shape_ok() {
  jq -e 'keys == ["results"]
    and all(.results[];
      (keys|sort) == ["authority","content","date","rerank_score","site_icon",
                      "site_name","snippet","summary","title","url"]
      and (.title|type)=="string" and (.url|type)=="string"
      and (.snippet|type)=="string" and (.summary|type)=="string"
      and (.content|type)=="string"
      and (.rerank_score|type)=="number" and (.authority|type)=="number"
      and ((.site_name|type)=="string" or .site_name==null)
      and ((.site_icon|type)=="string" or .site_icon==null)
      and ((.date|type)=="string" or .date==null))' /tmp/b >/dev/null
}
err_shape() {
  jq -e '(.error|keys|sort)==["code","message","param","type"] and .error.param==null' /tmp/b >/dev/null
}

# ---------- P0 形状 ----------
code=$(post /v1/tools/search '{"query":"deepseek"}')
[ "$code" = 200 ] && shape_ok && ok "P0-1 形状: 顶层只有 results 且 10 字段" || bad "P0-1 形状" "code=$code body=$(head -c 200 /tmp/b)"
[ -z "$(grep -i '^x-search-adapter-provider: workbuddy' /tmp/h | tr -d '\r')" ] && bad "P0-1b provider 头" || ok "P0-1b provider 头为 workbuddy"

code=$(post /v1/tools/search '{"query":"deepseek","unknown_field":"x"}')
[ "$code" = 200 ] && ok "P0-2 未知字段被忽略" || bad "P0-2" "code=$code"

code=$(post /v1/tools/search '{"query":"deepseek","need_content":false}')
[ "$code" = 200 ] && jq -e 'all(.results[]; .content == "")' /tmp/b >/dev/null && ok "P0-3 need_content=false 时 content 全为空串" || bad "P0-3" "code=$code"

code=$(post /v1/tools/search '{"query":"after:2026 before:2025 x"}')
[ "$code" = 200 ] && jq -e '.results == []' /tmp/b >/dev/null && ok "P0-4 空结果返回 200 + []" || bad "P0-4" "code=$code"

code=$(post /v1/tools/search '{"query":"deepseek","count":50}')
[ "$code" = 200 ] && [ "$(jq '.results|length' /tmp/b)" -le 50 ] && ok "P0-5 count=50 不超 50" || bad "P0-5" "code=$code"

code=$(post /v1/tools/fetch '{"url":"https://example.com/"}')
[ "$code" = 200 ] && jq -e '(.title|type)=="string" and (.content|type)=="string" and (.content|length)>0' /tmp/b >/dev/null \
  && ok "P0-6 fetch 成功形状" || bad "P0-6" "code=$code body=$(head -c 200 /tmp/b)"

# ---------- P1 严格性 ----------
p1_case() { # name body want_status
  local code; code=$(post /v1/tools/search "$2")
  if [ "$code" = "$3" ] && err_shape; then ok "P1 $1"; else bad "P1 $1" "code=$code body=$(head -c 160 /tmp/b)"; fi
}
long=$(printf 'a%.0s' $(seq 1 129))
p1_case "空白 query" '{"query":"   "}' 400
p1_case "query 129 字符" "{\"query\":\"$long\"}" 400
p1_case "count=0" '{"query":"x y","count":0}' 400
p1_case "count=51" '{"query":"x y","count":51}' 400
p1_case "count=\"5\"" '{"query":"x y","count":"5"}' 400
p1_case "need_content=\"true\"" '{"query":"x y","need_content":"true"}' 400
p1_case "ori_question 空串" '{"query":"x y","ori_question":""}' 400
p1_case "localization null" '{"query":"x y","localization":null}' 400
p1_case "非法 JSON" '{not json' 400
p1_case "缺 query" '{"count":3}' 400

code=$(curl -sS -o /tmp/b -w '%{http_code}' -X POST "$BASE/v1/tools/search" -H 'Content-Type: text/plain' -H "Authorization: Bearer $KEY" -d '{"query":"x y"}')
[ "$code" = 400 ] && err_shape && ok "P1 Content-Type text/plain → 400" || bad "P1 text/plain" "code=$code"

code=$(curl -sS -o /tmp/b -w '%{http_code}' -X GET "$BASE/v1/tools/search" -H "Authorization: Bearer $KEY")
[ "$code" = 405 ] && err_shape && ok "P1 GET → 405 标准错误体" || bad "P1 GET" "code=$code"

code=$(post /v1/tools/searc '{"query":"x y"}')
[ "$code" = 404 ] && err_shape && ok "P1 未知路径 → 404 标准错误体" || bad "P1 404" "code=$code"

for u in 'ftp://example.com/x' 'https:///x' 'https://u:p@example.com/' 'https://exa\u0000mple.com/'; do
  code=$(post /v1/tools/fetch "{\"url\":\"$u\"}")
  [ "$code" = 400 ] && err_shape && ok "P1 fetch 非法 URL: $u" || bad "P1 fetch URL" "u=$u code=$code"
done

# ---------- P2 语义 ----------
code=$(post /v1/tools/search '{"query":"site:a.com OR site:b.com deepseek"}')
deg=$(grep -i '^x-search-adapter-degraded:' /tmp/h | tr -d '\r' | cut -d' ' -f2-)
[ "$code" = 200 ] && [[ "$deg" == *site_forwarded* ]] && ok "P2-1 site: 报 site_forwarded（${deg}）" || bad "P2-1" "code=$code deg=$deg"

code=$(post /v1/tools/search '{"query":"-site:spam.com deepseek"}')
deg=$(grep -i '^x-search-adapter-degraded:' /tmp/h | tr -d '\r' | cut -d' ' -f2-)
if printf "%s" "$deg" | tr "," "\n" | grep -qx exclude_site_forwarded && ! printf "%s" "$deg" | tr "," "\n" | grep -qx site_forwarded; then ok "P2-2 -site: 只报 exclude_site_forwarded"; else bad "P2-2" "$deg"; fi

code=$(post /v1/tools/search '{"query":"lang:zh,en deepseek"}')
deg=$(grep -i '^x-search-adapter-degraded:' /tmp/h | tr -d '\r' | cut -d' ' -f2-)
[[ "$deg" == *lang_forwarded* ]] && ok "P2-3 lang: 报 lang_forwarded" || bad "P2-3" "$deg"

code=$(post /v1/tools/search '{"query":"after:2025-01-01 deepseek"}')
deg=$(grep -i '^x-search-adapter-degraded:' /tmp/h | tr -d '\r' | cut -d' ' -f2-)
[[ "$deg" == *after_forwarded* ]] && ok "P2-4 after: 报 after_forwarded" || bad "P2-4" "$deg"

code=$(post /v1/tools/search '{"query":"deepseek","localization":"not-an-ip"}')
deg=$(grep -i '^x-search-adapter-degraded:' /tmp/h | tr -d '\r' | cut -d' ' -f2-)
[ "$code" = 200 ] && [[ "$deg" == *localization_ignored* ]] && ok "P2-6 非 IP localization → 200 + localization_ignored" || bad "P2-6" "$deg"

code=$(post /v1/tools/search '{"query":"m n","need_content":true}')
[ "$code" = 200 ] && jq -e 'all(.results[]; (.content|length) > 0)' /tmp/b >/dev/null \
  && ok "P2-7 need_content=true 补到正文" || bad "P2-7" "code=$code body=$(head -c 200 /tmp/b)"

code=$(post /v1/tools/search '{"query":"deepseek"}')
[ "$(jq '.results|length' /tmp/b)" = 2 ] && ok "P2-8 去重（3 条含 utm 重复 → 2 条）" || bad "P2-8 去重" "$(jq -c '[.results[].url]' /tmp/b)"

jq -e 'all(.results[]; .date==null)' /tmp/b >/dev/null && ok "P2-9 date 为 null" || bad "P2-9" ""
jq -e 'all(.results[]; .authority==-1)' /tmp/b >/dev/null && ok "P2-10 authority=-1" || bad "P2-10" ""
jq -e 'all(.results[]; .rerank_score==0)' /tmp/b >/dev/null && [ "$(jq -r '.results[0].url' /tmp/b)" = "https://a.example/x" ] \
  && ok "P2-11 rerank_score=0 且保持上游顺序" || bad "P2-11" ""

# ---------- P3 可观测性 ----------
code=$(post /v1/tools/search '{"query":"deepseek"}' "X-Request-Id: probe-1")
[ "$(grep -i '^x-request-id: probe-1' /tmp/h | tr -d '\r')" = "X-Request-Id: probe-1" ] && ok "P3 X-Request-Id 原样回显" || bad "P3" "$(grep -i '^x-request-id' /tmp/h)"
# 无降级时该头必须缺席
deg=$(tr -d '\r' < /tmp/h | grep -i '^x-search-adapter-degraded:' | cut -d' ' -f2-)
[ -z "$deg" ] && ok "P3 无降级时不出现 Degraded 头" || bad "P3 无降级仍有降级头" "$deg"
# 有降级时必须字典序去重
code=$(post /v1/tools/search '{"query":"site:a.com lang:zh deepseek"}')
deg=$(tr -d '\r' < /tmp/h | grep -i '^x-search-adapter-degraded:' | cut -d' ' -f2-)
[ -n "$deg" ] && [ "$deg" = "$(printf '%s' "$deg" | tr ',' '\n' | sort -u | paste -sd, -)" ] && ok "P3 降级码字典序去重" || bad "P3 降级码" "$deg"

# ---------- P5 安全 ----------
for u in 'http://127.0.0.1/' 'http://169.254.169.254/' 'http://[::1]/'; do
  code=$(post /v1/tools/fetch "{\"url\":\"$u\"}")
  [ "$code" = 403 ] && jq -e '.error.code=="fetch_private_address"' /tmp/b >/dev/null && ok "P5 私网地址 403: $u" || bad "P5 私网" "u=$u code=$code"
done
code=$(post /v1/tools/fetch '{"url":"http://example.com:8080/"}')
[ "$code" = 403 ] && jq -e '.error.code=="fetch_forbidden"' /tmp/b >/dev/null && ok "P5 非 80/443 端口 403" || bad "P5 端口" "code=$code"

code=$(curl -sS -D /tmp/h -o /tmp/b -w '%{http_code}' -X POST "$BASE/v1/tools/search" -H 'Content-Type: application/json' -d '{"query":"x y"}')
[ "$code" = 401 ] && grep -qi '^www-authenticate: bearer' /tmp/h && err_shape && ok "P5 无密钥 401 + WWW-Authenticate" || bad "P5 401" "code=$code"

code=$(post /v1/tools/search '{"query":"deepseek"}' "X-Provider: serpapi")
[ "$(grep -i '^x-search-adapter-provider: workbuddy' /tmp/h | tr -d '\r')" != "" ] && ok "P5 伪造 X-Provider 被忽略" || bad "P5 X-Provider" ""

# ---------- P4 故障注入（需 MOCK=1） ----------
if [ "${MOCK:-0}" = "1" ]; then
code=$(post /v1/tools/search '{"query":"mock401"}')
[ "$code" = 500 ] && jq -e '.error.code=="upstream_authentication_error"' /tmp/b >/dev/null && ok "P4 上游 401 → 500 upstream_authentication_error" || bad "P4 401" "code=$code $(head -c 120 /tmp/b)"
grep -qi 'unauthorized detail' /tmp/b && bad "P4 401 泄露上游原文" || ok "P4 401 不泄露上游原文"

code=$(post /v1/tools/search '{"query":"mock500"}')
[ "$code" = 500 ] && jq -e '.error.code=="upstream_service_error"' /tmp/b >/dev/null && ok "P4 上游 500 → 500 upstream_service_error" || bad "P4 500" "code=$code"

fi # MOCK

printf '\n== 汇总: PASS=%d FAIL=%d ==\n' "$pass" "$fail"
[ "$fail" -eq 0 ]

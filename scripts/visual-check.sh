#!/usr/bin/env bash
#
# 视觉回归：用 headless Chrome 对控制面板做多视口截图，产物写入 docs/
#
# 用法:
#   scripts/visual-check.sh                     # 默认 1440x900 + 500x900
#   VC_VIEWPORTS="1440x900 2048x1320" scripts/visual-check.sh
#
# 注：headless Chrome 的最小布局视口约为 500px，请求更小宽度时页面会
# 按 500px 排版再裁剪，截出来的图与实际手机会不一致，因此窄屏取 500x900。
# 需要验真实 375px 效果时，请用浏览器开发者工具的设备模拟。
#
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
STATIC="$ROOT/server/static"
OUT="$ROOT/docs"
PORT="${VC_PORT:-8899}"
PREFIX="lite-agent-panel.visual-check"

CHROME="${VC_CHROME:-/Applications/Google Chrome.app/Contents/MacOS/Google Chrome}"
VIEWPORTS="${VC_VIEWPORTS:-1440x900 500x900}"

if [ ! -x "$CHROME" ]; then
  echo "找不到 Chrome: $CHROME" >&2
  echo "可通过 VC_CHROME=/path/to/chrome 指定" >&2
  exit 1
fi

if [ ! -f "$STATIC/index.html" ]; then
  echo "找不到 $STATIC/index.html" >&2
  exit 1
fi

mkdir -p "$OUT"

python3 -m http.server "$PORT" --directory "$STATIC" >/dev/null 2>&1 &
SRV_PID=$!
trap 'kill "$SRV_PID" 2>/dev/null || true' EXIT
sleep 1

CAPTURES=()
for vp in $VIEWPORTS; do
  W="${vp%x*}"
  H="${vp#*x}"
  PNG="$OUT/$PREFIX.$vp.dark.png"

  echo "→ 渲染 $vp"
  "$CHROME" --headless=new --disable-gpu --no-sandbox --hide-scrollbars \
    --force-device-scale-factor=1 --window-size="$W,$H" \
    --virtual-time-budget=3000 \
    --screenshot="$PNG" "http://127.0.0.1:$PORT/index.html" >/dev/null 2>&1

  if [ ! -s "$PNG" ]; then
    echo "截图失败: $PNG" >&2
    exit 1
  fi
  CAPTURES+=("$vp|$PNG")
  echo "  $(basename "$PNG") ($(wc -c < "$PNG" | tr -d ' ') bytes)"
done

# 生成元数据（与 docs/ 下既有的 visual-check.json 同构）
python3 - "$ROOT" "$OUT" "$PREFIX" "${CAPTURES[@]}" <<'PY'
import hashlib, json, os, sys

root, out, prefix = sys.argv[1], sys.argv[2], sys.argv[3]
captures = []
for item in sys.argv[4:]:
    vp, path = item.split("|", 1)
    w, h = vp.split("x")
    with open(path, "rb") as f:
        data = f.read()
    captures.append({
        "viewport": {"width": int(w), "height": int(h), "theme": "dark"},
        "path": os.path.relpath(path, root),
        "bytes": len(data),
        "sha256": hashlib.sha256(data).hexdigest(),
    })

artifacts = []
for name in ("index.html", "app.css", "app.js"):
    p = os.path.join(root, "server", "static", name)
    if os.path.exists(p):
        with open(p, "rb") as f:
            data = f.read()
        artifacts.append({
            "path": os.path.join("server/static", name),
            "bytes": len(data),
            "sha256": hashlib.sha256(data).hexdigest(),
        })

doc = {
    "schemaVersion": 1,
    "ok": True,
    "command": "visual-check",
    "evidenceKind": "automated-browser",
    "status": "pass",
    "visualReview": "pending",
    "artifacts": artifacts,
    "chrome": {"status": "available"},
    "captures": captures,
}

path = os.path.join(out, "lite-agent-panel.visual-check.json")
with open(path, "w", encoding="utf-8") as f:
    json.dump(doc, f, ensure_ascii=False, indent=2)
    f.write("\n")
print(f"→ 元数据: {os.path.relpath(path, root)}")
PY

echo "✅ 视觉回归完成"

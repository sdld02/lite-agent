# lite-agent 构建工具
# 用法:
#   make build       - 构建当前平台
#   make build-all   - 构建所有平台 (Linux / macOS / Windows)
#   make clean       - 清理构建产物
#   make help        - 显示帮助

# 项目信息
APP_NAME    := lite-agent
MODULE      := lite-agent
BUILD_DIR   := bin
MAIN_FILE   := .

# 版本信息（可通过命令行传入）
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo "dev")
BUILD_TIME := $(shell date -u '+%Y-%m-%d_%H:%M:%S')
GIT_COMMIT := $(shell git rev-parse --short HEAD 2>/dev/null || echo "unknown")

# Go 编译器标志
LDFLAGS := -s -w \
	-X 'main.Version=$(VERSION)' \
	-X 'main.BuildTime=$(BUILD_TIME)' \
	-X 'main.GitCommit=$(GIT_COMMIT)'

# 目标平台
PLATFORMS := linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 windows/amd64 windows/arm64

# 颜色输出
GREEN  := \033[0;32m
CYAN   := \033[0;36m
RESET  := \033[0m

.PHONY: all build build-all reload clean help assets

# 默认目标：构建当前平台
all: build

## 构建当前平台
build:
	@echo "$(CYAN)🔨 构建当前平台...$(RESET)"
	@mkdir -p $(BUILD_DIR)
	go build -ldflags "$(LDFLAGS)" -o $(BUILD_DIR)/$(APP_NAME) $(MAIN_FILE)
	@echo "$(GREEN)✅ 构建完成: $(BUILD_DIR)/$(APP_NAME)$(RESET)"

## 构建并重启服务，让「正在运行的进程」用上新二进制
##
## 为什么单独需要这个目标：go build 是「写新文件 + rename」，磁盘上的
## inode 换了，但已经运行的服务进程仍持有旧 inode，继续执行旧代码。
## 只 build 不 restart，改动不会生效（可用 `lsof -p <pid> | grep txt`
## 对比进程 inode 与磁盘 inode 验证）。
##
## ⚠️ 必须在外部终端执行：重启会终止正在运行的 agent 会话。
##    请在 agent 之外的终端里跑，不要通过 agent 的 shell 工具调用。
reload: build
	@echo "$(CYAN)🔄 重启服务...$(RESET)"
	@if [ "$$(uname -s)" = "Darwin" ]; then \
		launchctl kickstart -k gui/$$(id -u)/$(APP_NAME); \
	else \
		./$(BUILD_DIR)/$(APP_NAME) service restart; \
	fi
	@sleep 1
	@echo "$(GREEN)✅ 已重启$(RESET)"

## 构建所有平台
build-all:
	@echo "$(CYAN)🔨 开始跨平台构建...$(RESET)"
	@mkdir -p $(BUILD_DIR)
	@for platform in $(PLATFORMS); do \
		GOOS=$${platform%/*} ; \
		GOARCH=$${platform#*/} ; \
		output=$(BUILD_DIR)/$(APP_NAME)-$${GOOS}-$${GOARCH} ; \
		if [ "$${GOOS}" = "windows" ]; then \
			output=$${output}.exe ; \
		fi ; \
		echo "  → 构建 $${GOOS}/$${GOARCH}..." ; \
		GOOS=$${GOOS} GOARCH=$${GOARCH} go build -ldflags "$(LDFLAGS)" -o $${output} $(MAIN_FILE) || exit 1 ; \
	done
	@echo ""
	@echo "$(GREEN)✅ 全部构建完成！$(RESET)"
	@echo ""
	@ls -lh $(BUILD_DIR)/

## 安装为开机自启服务（用户级，免特权）
service-install: build
	@./$(BUILD_DIR)/$(APP_NAME) service install --level=user

## 安装为系统级服务（开机即启，需 sudo）
service-install-system: build
	@sudo ./$(BUILD_DIR)/$(APP_NAME) service install --level=system

## 卸载服务
service-uninstall:
	@./$(BUILD_DIR)/$(APP_NAME) service uninstall

## 查看服务状态
service-status:
	@./$(BUILD_DIR)/$(APP_NAME) service status

## 查看静态资源体积（原始 / gzip）
assets:
	@echo "$(CYAN)📦 静态资源体积$(RESET)"
	@for f in server/static/index.html server/static/app.css server/static/app.js; do \
		if [ -f "$$f" ]; then \
			raw=$$(wc -c < "$$f"); \
			gz=$$(gzip -c "$$f" | wc -c); \
			printf "  %-32s %8s B  →  %7s B (gzip)\n" "$$f" "$$raw" "$$gz"; \
		fi \
	done
	@echo ""
	@echo "  注：服务端已内置 gzip（server/static_handler.go），无需构建期压缩。"

## 清理构建产物
clean:
	@echo "$(CYAN)🧹 清理构建产物...$(RESET)"
	@rm -rf $(BUILD_DIR)
	@echo "$(GREEN)✅ 清理完成$(RESET)"

## 显示帮助
help:
	@echo "lite-agent 构建工具"
	@echo ""
	@echo "可用命令:"
	@sed -n 's/^## //p' $(MAKEFILE_LIST) | sort | column -t -s ':' | sed 's/^/  make /'

# 禁止将目标名当作文件处理
.DEFAULT_GOAL := help

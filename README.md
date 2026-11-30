# feedsystem_video_go

基于 Go + React 的短视频 Feed 系统，含账号、视频、点赞、评论、关注、Feed 流、私信、通知，支持 Redis 缓存、RabbitMQ 异步 Worker、分片上传、SSE 实时推送、Docker Compose 部署。

## 前端技术栈

前端位于 `frontend/`，使用 React 19、TypeScript、Vite 8、React Router 7 和 TanStack Query 5。基础组件基于 Base UI 交互能力自行封装，使用 Tailwind CSS 4、语义主题变量和 Phosphor Icons 统一界面，支持浅色/深色主题、桌面侧栏和移动端导航。

推荐使用 Node.js 24；包管理器为 **npm**，依赖版本由 `frontend/package-lock.json` 锁定。页面路由、组件约定、认证和上传机制详见 [前端开发文档](frontend/README.md)，整体模块设计见 [项目设计](feedsystem_video_go项目设计.md)。

## 更完整的视频 Feed 流系统项目

[LeoninCS/GCFeed](https://github.com/LeoninCS/GCFeed) 是更为全面完整的视频 Feed 流系统项目，覆盖更丰富的业务能力与工程实践。

## 功能

| 模块 | 功能 |
|------|------|
| 账号 | 注册、登录、Refresh Token、改名、改密、登出、头像上传、个人简介、主页统计 |
| 视频 | 普通上传、5MB 分片上传、断点续传、封面上传、发布、作者作品、详情缓存、#话题标签 |
| 点赞 | 点赞、取消点赞、是否已赞、已赞列表、RabbitMQ 异步落库、热度更新、SSE 通知 |
| 评论 | 发布、删除、列表、@username 提及通知、RabbitMQ 异步落库、热度更新 |
| 关注 | 关注、取关、粉丝列表、关注列表、粉丝/关注计数、SSE 通知 |
| Feed | 推荐流、关注流、点赞榜、热榜、话题流、冷热分离、游标分页、短视频沉浸播放 |
| 私信 | 发送私信、按对端用户查看最近 50 条会话 |
| 通知 | 点赞/评论/关注事件通知、提及通知、SSE 实时推送、通知列表、未读计数、已读标记 |
| 工程 | Docker Compose、`start.sh`、API/Worker 拆分运行、限流、pprof、健康检查 |

## Docker Compose 一键启动

```bash
docker compose up -d --build
```

访问：

- 前端：`http://localhost:5173`
- 后端 API：`http://localhost:8080`
- RabbitMQ 管理台：`http://localhost:15672`（`admin` / `password123`）

Docker Compose 会读取 `.env`，缺省使用 `feedsystem-dev-secret-key`。生产环境请修改 `JWT_SECRET`。

## 脚本启动

```bash
./start.sh
```

`start.sh` 默认启动 RabbitMQ、Redis、后端 API、Worker 与前端。常用开关：

```bash
env START_FRONTEND=0 ./start.sh       # API + Worker
env START_WORKER=0 ./start.sh         # API + 前端
env STOP_DOCKER=1 ./start.sh          # 退出时停止脚本拉起的 compose 服务
env CONFIG_PATH=configs/config.yaml ./start.sh
```

## 本地开发

先从项目根目录启动依赖：

```sh
docker compose up -d mysql redis rabbitmq
```

分别在独立终端启动 API 和 Worker：

```sh
cd backend
env CONFIG_PATH=configs/config.compose-local.yaml go run ./cmd
```

```sh
cd backend
env CONFIG_PATH=configs/config.compose-local.yaml go run ./cmd/worker
```

从项目根目录安装前端依赖并启动开发服务：

```sh
npm --prefix frontend ci
npm --prefix frontend run dev
```

Vite 默认使用 `http://localhost:5173`。开发服务把 `/api` 请求去掉前缀后转发到后端，并将 `/static` 媒体请求代理到同一后端。运行 Docker 前端时也会占用 5173，可用独立端口联调：

```sh
npm --prefix frontend run dev -- --port 5188 --strictPort
```

前端提交前检查：

```sh
npm --prefix frontend run format:check
npm --prefix frontend test
npm --prefix frontend run build
```

构建产物位于 `frontend/dist/`。更新已运行的 Docker 前端时，在项目根目录执行 `docker compose up -d --build frontend`。

## CI

GitHub Actions 配置位于 `.github/workflows/ci.yml`，在 Pull Request 以及推送到 `main`、`master` 时运行。

- 后端：Go 1.24.x，执行 `go mod download`、`go vet ./...`、`go test -race -count=1 ./...`
- 前端：工作流当前使用 Node.js 22，执行 `npm ci`、`npm run build`。Docker 构建使用 Node.js 24；`npm test` 和 `npm run format:check` 目前需在本地运行。

## 接口清单

### 账号 `/account`
| 方法 | 路径 | 鉴权 | 说明 |
|------|------|------|------|
| POST | `/register` | 否 | 注册（限流 5次/时/IP） |
| POST | `/login` | 否 | 登录，返回 access_token + refresh_token |
| POST | `/refresh` | 否 | 刷新 access_token（用 refresh_token） |
| POST | `/changePassword` | 否 | 改密码（需旧密码） |
| POST | `/findByID` | 否 | 按 ID 查用户 |
| POST | `/findByUsername` | 否 | 按用户名查 |
| POST | `/getProfile` | 否 | 用户主页（视频数/获赞/粉丝数） |
| POST | `/logout` | JWT | 登出（同时失效双 token） |
| POST | `/rename` | JWT | 改名 |
| POST | `/uploadAvatar` | JWT | 上传头像（jpg/png/webp，≤10MB） |
| POST | `/updateProfile` | JWT | 更新简介/头像 |

登录采用单账号单会话，新登录替代旧会话。Access Token 为 15 分钟 JWT；Refresh Token 是随机字符串，登录时有效期为 **7 × 24 小时**；每次刷新成功后滑动续期至本次刷新时间起 **7 × 24 小时**，保留原 refresh token，不设自首次登录起的总时长上限。改名不续期；连续七天未成功刷新则需重新登录。MySQL 登录时同时保存双令牌和 `accounts.refresh_token_expires_at`，刷新时在行锁事务中同时更新 access token 和刷新期限，Redis 刷新映射的 TTL 由剩余期限计算，只加速账户定位；缓存命中、缺失或不可用时均须核对数据库当前凭证和期限。到期（含恰好等于期限）、已撤销或旧会话缺少期限时，刷新返回 401，需重新登录。

启动时现有 `AutoMigrate` 会增加可空的刷新期限列；尚无持久化刷新期限的旧记录保持 NULL，不补发七天有效期，因此这类旧登录会话下一次刷新时需要重新登录；已有非空期限的会话可在到期前正常刷新并续期。退出和改密清空双令牌及期限，即使访问令牌已为空或 Redis 删除失败，也会清理数据库刷新资格。刷新写入通过行锁事务重新验证当前凭证和期限，防止已读出的旧请求覆盖后续退出或新登录；成功刷新后，两种查找路径都会尽力更新访问令牌缓存和两条刷新映射的 TTL；缓存写入失败不会回滚已提交的续期，后续仍以 MySQL 为准。本次修复不解决访问令牌缓存的全部并发一致性问题，SSE 的会话撤销校验也保持现状。

账号会话集成测试使用 `TEST_MYSQL_DSN`（需允许创建/删除临时数据库，不应指向生产环境），Redis 使用内存模拟；未配置 DSN 时数据库测试会跳过。运行方式：`go test -race -count=1 ./internal/account`（在 `backend/` 下，DSN 需启用 `parseTime=true`）。

### 视频 `/video`
| 方法 | 路径 | 鉴权 | 说明 |
|------|------|------|------|
| POST | `/publish` | JWT | 发布视频（自动提取 #话题） |
| POST | `/uploadVideo` | JWT | 上传视频文件（mp4，≤200MB） |
| POST | `/uploadCover` | JWT | 上传封面（jpg/png/webp，≤10MB） |
| POST | `/chunk/init` | JWT | 初始化分片上传（文件 MD5、大小、分片数） |
| POST | `/chunk/upload` | JWT | 上传单个分片（multipart，含分片 MD5 校验） |
| POST | `/chunk/status` | JWT | 查询已上传分片 |
| POST | `/chunk/complete` | JWT | 合并分片并返回 play_url |
| POST | `/listByAuthorID` | 否 | 按作者查视频 |
| POST | `/getDetail` | 否 | 视频详情缓存 |

### 点赞 `/like`
| 方法 | 路径 | 鉴权 | 说明 |
|------|------|------|------|
| POST | `/like` | JWT | 点赞 |
| POST | `/unlike` | JWT | 取消点赞 |
| POST | `/isLiked` | JWT | 是否已赞 |
| POST | `/listMyLikedVideos` | JWT | 我赞过的视频 |

### 评论 `/comment`
| 方法 | 路径 | 鉴权 | 说明 |
|------|------|------|------|
| POST | `/listAll` | 否 | 评论列表（分页200，按时间升序） |
| POST | `/publish` | JWT | 发布评论（支持 @username 提及） |
| POST | `/delete` | JWT | 删除评论 |

### 关注 `/social`
| 方法 | 路径 | 鉴权 | 说明 |
|------|------|------|------|
| POST | `/follow` | JWT | 关注 |
| POST | `/unfollow` | JWT | 取关 |
| POST | `/getAllFollowers` | JWT | 粉丝列表（含粉丝数） |
| POST | `/getAllVloggers` | JWT | 关注列表（含关注数） |
| POST | `/getCounts` | JWT | 粉丝/关注计数 |

关注和取关在 API 内同步提交 MySQL 事务，更新 `socials` 关系与被关注账号的 `accounts.follower_count`。关注提交后发布 RabbitMQ 通知，发布失败只记日志。关注流从账号行读取粉丝数判断大 V。个人关注数仍按关注关系查询。

从旧版本升级时，先停止旧版 API 和独立 Worker，再启动新版 API。启动迁移会新增粉丝数字段并从已有关注关系回填；旧进程同时写入会绕过计数事务。旧版 RabbitMQ 的 `social.events` **队列**已退役，确认旧 Worker 停止后可清理该队列，保留同名交换机与 `notification.social` 队列。

### Feed `/feed`
| 方法 | 路径 | 鉴权 | 说明 |
|------|------|------|------|
| POST | `/listLatest` | 软鉴权 | 最新视频（游标分页） |
| POST | `/listLikesCount` | 软鉴权 | 点赞排行（复合游标） |
| POST | `/listByPopularity` | 软鉴权 | 热度榜（快照分页） |
| POST | `/listByFollowing` | JWT | 关注流（发布时间 + ID 复合游标） |
| POST | `/listByTag` | 软鉴权 | 按 #话题 浏览 |

关注流第一页发送 `{"limit":12}`，后续将响应的 `next_cursor` 原样作为 `cursor` 传回，例如：

```json
{"limit":12,"cursor":{"time":"2026-01-01T10:00:00.123456Z","id":102}}
```

排序为 `create_time DESC, id DESC`，只返回当前关注作者的作品。时间字符串保留数据库精度，前端不要转换、截断或从视频展示用的 `create_time` 生成游标。服务端多查一条判断 `has_more`；结束时 `has_more=false`、`next_cursor=null`。旧关注流协议的 `latest_time` 已停用，传入会返回 400；部署时须同步更新前后端。

关注流已接入普通作者 inbox 与大 V 作者作品列表的堆归并，各 Redis 来源按复合游标倒序取至多一页加一条候选，来源缺失、作者集合不匹配或缓存候选不足时查询 MySQL；不会缓存整页的点赞状态。重建与关注变更并发的版本隔离暂未实现。复合游标保证排序边界，不提供跨页快照；刷新首页才能获取游标之前的新内容，关注变化按每次请求时的关系生效。学习说明见 [关注流分页](docs/following-feed-pagination.md)。

### 通知 `/notification`
| 方法 | 路径 | 鉴权 | 说明 |
|------|------|------|------|
| GET | `/stream?token=<access_token>` | 是 | SSE 实时推送，也支持 `Authorization: Bearer <token>` |
| POST | `/list` | 是 | 最近 50 条通知 |
| POST | `/markRead` | 是 | 标记已读；传 `id` 标记单条，省略 `id` 标记全部 |
| POST | `/unreadCount` | 是 | 未读计数 |

### 私信 `/message`
| 方法 | 路径 | 鉴权 | 说明 |
|------|------|------|------|
| POST | `/send` | JWT | 发送私信 |
| POST | `/list` | JWT | 对话列表 |

## 环境变量

| 变量 | 默认值 | 说明 |
|------|--------|------|
| `JWT_SECRET` | `feedsystem-dev-secret-key` | JWT 签名密钥，生产须改 |
| `SERVER_PORT` | `8080` | 后端监听端口 |
| `MYSQL_HOST` / `MYSQL_PORT` | 配置文件值 | MySQL 地址 |
| `MYSQL_USER` / `MYSQL_PASSWORD` | 配置文件值 | MySQL 账号密码 |
| `MYSQL_ROOT_PASSWORD` | `123456` | MySQL root 密码 |
| `MYSQL_DATABASE` | `feedsystem` | MySQL 数据库名 |
| `REDIS_HOST` / `REDIS_PORT` | 配置文件值 | Redis 地址 |
| `REDIS_PASSWORD` | `123456` | Redis 密码 |
| `REDIS_DB` | `0` | Redis DB |
| `RABBITMQ_HOST` / `RABBITMQ_PORT` | 配置文件值 | RabbitMQ 地址 |
| `RABBITMQ_USER` / `RABBITMQ_PASS` | `admin` / `password123` | RabbitMQ 账号 |

详见 `.env.example`。

## 运维与可观测性

- `GET /healthz` 返回后端健康状态。
- 本地配置默认开启 pprof：API `localhost:6060`，Worker `localhost:6061`。
- 上传文件写入 `backend/.run/uploads`；Docker 环境挂载到 `backend_uploads` volume。
- Redis 用于 Token 缓存、视频实体缓存、Feed 时间线、热榜窗口、分片上传会话。
- 详情与 Feed 共用 Redis 视频实体 key，减少重复存储并补齐写后失效；Feed 保留原有本地缓存、读取与回填策略。
- RabbitMQ Topic Exchange 覆盖点赞、评论、关注、热度、视频时间线事件，并配置 DLX。

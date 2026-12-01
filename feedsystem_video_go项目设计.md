# feedsystem_video_go

> 项目介绍：本项目是一款由 Go + React 19 开发的短视频 Feed 流系统，提供账号、视频、点赞、评论、关注（Social）、Feed、私信与通知接口，并通过 Redis、RabbitMQ、分片上传、SSE 与 Docker Compose 提升性能、体验和部署效率。

本文按当前仓库实现整理；接口以 `backend/internal/http/router.go` 与请求/响应结构为准。原有架构图、表结构图与流程图保留作辅助说明，具体字段和执行路径以本文及代码为准。

# 技术栈

| 维度            | 组件/工具                    | 说明                                                         |
| --------------- | ---------------------------- | ------------------------------------------------------------ |
| 开发语言        | Go 1.24.5                  | 后端核心业务逻辑实现（API + Worker）。                       |
| Web 框架        | Gin                          | HTTP 路由注册、参数绑定、统一返回与中间件链（JWTAuth / SoftJWTAuth）。 |
| ORM 框架        | GORM                         | 模型定义、CRUD、启动时 AutoMigrate 自动迁移表结构。          |
| 持久化          | MySQL                        | 存储 `Account / Video / Like / Comment / Social / Tag / VideoTag / Message / Notification / OutboxMsg` 等表及统计字段（如 likes_count、popularity）。 |
| 缓存/排行榜     | Redis（可选）                | Token/Refresh Token 缓存、Feed 时间线、详情与 Feed 共用的视频实体缓存、热榜 ZSET、分片上传会话、接口限流计数。 |
| 消息队列        | RabbitMQ（可选）             | Topic 事件总线：`like.events`、`comment.events`、`social.events`、`video.popularity.events`、`video.timeline.events`、`video.fanout.events`；部分写操作支持发布失败后直写，消费者失败策略各异。 |
| 异步执行        | Worker（Go）                 | `cmd/worker`：LikeWorker/CommentWorker/PopularityWorker；API 进程内启动 OutboxPoller、TimelineConsumer、FanoutConsumer/FanoutWorker 与 NotificationWorker。 |
| 文件存储        | Local Disk（可替换对象存储） | 视频与封面文件存放本地目录（生产可替换为 OSS/S3/MinIO）。    |
| 容器化/依赖编排 | Docker / Docker Compose      | 一键拉起 RabbitMQ 等依赖（可配合 `./start.sh`），便于本地联调与部署环境一致性。 |
| 接口调试        | Postman Collection           | `test/postman.json`：预置变量、批量跑接口与部分断言脚本。    |
| 前端框架        | React 19 + TypeScript + Vite 8 | `frontend/` 单页应用，React Router 7 管理路由并按页面懒加载。 |
| 前端数据        | TanStack Query 5             | 管理请求缓存、分页、刷新和写操作后的查询失效；认证状态独立存储并通过 React 订阅。 |
| 界面组件        | Base UI + Tailwind CSS 4      | 自有基础组件与语义主题变量，支持浅深色主题、响应式布局和键盘交互；Phosphor Icons 提供图标。 |
| 前端工程        | npm + Vitest + Prettier       | 锁定依赖、测试关键业务逻辑、统一代码格式；推荐 Node.js 24，Docker 使用同版本构建。 |
| 可观测性        | pprof / healthz              | `GET /healthz` 健康检查；本地 pprof 默认 API `localhost:6060`、Worker `localhost:6061`。 |

## 前端设计

前端入口为 `frontend/src/main.tsx`，依次挂载错误边界、TanStack Query Provider 和 BrowserRouter。`src/App.tsx` 定义路由和登录保护，`components/AppShell.tsx` 提供侧栏、搜索、主题切换和移动导航；页面位于 `src/pages/`，按需加载。

基础组件集中在 `src/components/ui/`。按钮提供主操作、次操作、弱操作和危险操作变体，统一尺寸、加载状态和禁用行为；表单字段关联标签与输入控件；弹窗、抽屉和标签页复用 Base UI 的焦点及键盘管理。主题变量、组件样式、页面布局分别位于 `styles/tokens.css`、`styles/components.css` 和 `styles/layout.css`。

认证由 `src/lib/auth.ts` 管理，使用 `useSyncExternalStore` 订阅，保留 `access_token`、`refresh_token` 本地存储键。API Client 在 401 时共享一次刷新请求并重试；账号切换或退出会取消查询并清空缓存。受保护页面在未登录时跳转登录页，并保留登录后的返回地址。

发现页提供最新推荐、关注流和点赞榜，默认网格浏览，也可切换沉浸播放。每页请求 12 条，网格通过“加载更多”翻页，沉浸模式在接近末尾时自动预取，并仅保留当前视频及前后相邻视频的播放器。搜索只过滤当前已加载的标题与作者，不是服务端全量搜索。人气热榜使用独立路由 `/hot`；私信会话每 15 秒刷新一次。

视频上传由 `src/lib/upload.ts` 处理：5 MB 分片、文件与分片 MD5 校验、最多三路并发，每片最多三次尝试。重新提交同一文件时复用服务端返回的已上传分片；失败后等待正在执行的分片结束，再允许用户重试。

开发环境通过 Vite 代理 `/api` 和 `/static`；部署时由 Nginx 托管静态产物、回退客户端路由并反向代理后端接口与媒体。具体页面、运行命令及组件使用约定见 [前端开发文档](frontend/README.md)。

## 模块设计

以下表格概括业务字段与职责，`{}` 表示无业务数据的成功响应（通常含 `message`）；未标注 HTTP 路由的 Service 行是职责概览。接口没有统一响应包装：账号查询、视频详情及部分列表直接返回对象或数组，Feed 返回 `video_list`，具体 JSON 以对应 Handler 为准。

### 用户系统

#### 表设计

![image-20251226232237606](picture/用户表.png)

#### 相关方法

| 层级              | 方法/路由                                                    | 输入 -> 输出                                   | 存储(MySQL/Redis) | 核心说明                                                     |
| ----------------- | ------------------------------------------------------------ | ---------------------------------------------- | ----------------- | ------------------------------------------------------------ |
| Handler           | POST `/account/register`                                     | `{username,password}` -> `{message}`           | MySQL ✅           | 注册账号；密码 bcrypt 哈希入库。                             |
| Handler           | POST `/account/login`                                        | `{username,password}` -> `{token,refresh_token,account_id,username}` | MySQL ✅ / Redis ✅ | 登录成功同时写双令牌及 `refresh_token_expires_at`（登录时间 + 7 × 24 小时）；Redis 写 `account:<id>`、`account:<id>:refresh`、`refresh:<token>`。 |
| Handler           | POST `/account/refresh`                                      | `{refresh_token}` -> `{token,account_id,username}` | MySQL ✅ / Redis ✅ | Refresh Token 换取新的 access token；Redis 仅定位账户，所有路径检查 DB 当前凭证和期限，行锁事务重新验证后同时更新 access token 和刷新期限，续至本次刷新起 7 × 24 小时；保留原刷新凭证。 |
| Handler           | POST `/account/changePassword`                               | `{username,old_password,new_password}` -> `{}` | MySQL ✅ / Redis ✅ | 修改密码成功后清空双令牌及刷新期限，撤销当前会话。 |
| Handler           | POST `/account/findByID`                                     | `{id}` -> `{account}`                          | MySQL ✅           | 按 ID 查用户。                                               |
| Handler           | POST `/account/findByUsername`                               | `{username}` -> `{account}`                    | MySQL ✅           | 按用户名查用户（前端常用保存 accountId/vloggerId）。         |
| Handler           | POST `/account/getProfile`                                   | `{account_id}` -> `{account,video_count,total_likes,follower_count,vlogger_count}` | MySQL ✅ | 用户主页聚合统计。                                           |
| Handler           | POST `/account/rename`                                       | `{new_username}` -> `{token}`                  | MySQL ✅ / Redis ✅ | 改名并**生成新 JWT**；旧 token 立即失效；更新 DB/Redis。     |
| Handler           | POST `/account/logout`                                       | `{}` -> `{}`                                   | MySQL ✅ / Redis ✅ | 清空 DB token 并删除 Redis token；旧 token 立即失效。        |
| Handler           | POST `/account/uploadAvatar`                                 | multipart `file` -> `{avatar_url}`             | Local Disk ✅ / MySQL ✅ | 支持 `.jpg/.jpeg/.png/.webp`，最大 10MB，写入 `.run/uploads/avatars/<accountID>/`。 |
| Handler           | POST `/account/updateProfile`                                | `{avatar_url,bio}` -> `{}`                     | MySQL ✅           | 更新头像 URL 与个人简介。                                    |
| Service | `Register/Login/Refresh/ChangePassword/FindByID/FindByUsername/GetProfile/Rename/Logout/UpdateProfile` | - | - | Access Token 15 分钟过期，Refresh Token 登录时有效期为 7 × 24 小时，每次成功刷新重新获得七天有效期，无总时长上限；DB 存储当前凭证和期限，改名不续期。 |

刷新期限字段为可空时间戳且不进入公开账户 JSON。启动时 `AutoMigrate` 为旧表添加该字段，旧记录保持 NULL，刷新时拒绝并要求重新登录，不自动续发七天。退出即使遇到空访问令牌或缓存删除失败，也会清空 DB 双令牌和期限。缓存命中及数据库回源共用刷新校验与双令牌缓存写入，成功提交后按新期限的剩余时间更新两条刷新映射 TTL；缓存失败不回滚 DB 续期。数据库回源按刷新令牌查询，不再向应用加载全部账户。访问令牌缓存并发一致性与 SSE 会话撤销校验仍是独立改进项。

### 视频系统

#### 表设计

![image-20251226232342038](picture/视频表.png)

#### 相关方法

| 层级              | 方法/路由                          | 输入 -> 输出                                          | 存储(MySQL/Redis) | 核心说明                                           |
| ----------------- | ---------------------------------- | ----------------------------------------------------- | ----------------- | -------------------------------------------------- |
| Handler           | POST `/video/uploadVideo`          | multipart `file` -> `{url,play_url}`                  | Local Disk ✅       | 普通视频上传，支持 `.mp4`，最大 200MB，写入 `.run/uploads/videos/<accountID>/<date>/`。 |
| Handler           | POST `/video/uploadCover`          | multipart `file` -> `{url,cover_url}`                 | Local Disk ✅       | 封面上传，支持 `.jpg/.jpeg/.png/.webp`，最大 10MB。 |
| Handler           | POST `/video/chunk/init`           | `{filename,file_size,chunk_size,total_chunks,file_hash}` -> `{upload_id,uploaded_chunks}` | Redis ✅ / Local Disk ✅ | 初始化分片上传；同一用户同一文件 hash 返回已有会话，用于断点续传。 |
| Handler           | POST `/video/chunk/upload`         | multipart `{upload_id,chunk_index,chunk_hash,file}` -> `{chunk_index}` | Redis ✅ / Local Disk ✅ | 单分片 MD5 校验后落盘到 `.run/uploads/tmp/<uploadID>/`。 |
| Handler           | POST `/video/chunk/status`         | `{upload_id}` -> `{upload_id,uploaded_chunks,total_chunks}` | Redis ✅ | 查询已上传分片，前端恢复进度。 |
| Handler           | POST `/video/chunk/complete`       | `{upload_id}` -> `{url,play_url}`                     | Redis ✅ / Local Disk ✅ | 检查分片完整后按顺序合并为 `.mp4`，清理临时文件与 Redis 会话。 |
| Handler           | POST `/video/publish`              | `{title,description,play_url,cover_url}` -> `{video}` | MySQL ✅ / Redis ✅ / MQ ✅ | JWT 保护；写视频记录与 Outbox 消息；从标题/描述提取 `#话题` 写入 `tags/video_tags`。 |
| Handler           | POST `/video/listByAuthorID`       | `{author_id}` -> `{videos[]}`                         | MySQL ✅           | 作者主页视频列表。                                 |
| Handler           | POST `/video/getDetail`            | `{id}` -> `{video_detail}`                            | MySQL ✅ / Redis ✅ | 视频详情缓存，使用互斥锁防击穿，变更时主动失效。     |
| Service | `UploadVideo/UploadCover/ChunkInit/ChunkUpload/ChunkStatus/ChunkComplete/Publish/ListByAuthorID/GetDetail` | - | - | `Publish` 通过事务同时写视频、Outbox 与标签关系；`GetDetail` 优先 Redis，未命中回源 MySQL 后回填。 |

### 点赞系统

#### 表设计

![image-20251226232421969](picture/点赞表.png)

#### 相关方法

| 层级              | 方法/路由             | 输入 -> 输出                 | 存储(MySQL/Redis/MQ)           | 核心说明                                                     |
| ----------------- | --------------------- | ---------------------------- | ------------------------------ | ------------------------------------------------------------ |
| Handler           | POST `/like/isLiked`  | `{video_id}` -> `{is_liked}` | MySQL ✅                        | JWT 保护；判断当前用户是否点赞该视频。                       |
| Handler           | POST `/like/like`     | `{video_id}` -> `{}`         | MQ ✅(可选) / MySQL ✅ / Redis ✅ | 优先发布 `like.events`（`like.like`）与热度增量事件；发布失败降级直写。 |
| Handler           | POST `/like/unlike`   | `{video_id}` -> `{}`         | MQ ✅(可选) / MySQL ✅ / Redis ✅ | 同上（`like.unlike`）；更新 likes_count 与 popularity。      |
| Handler           | POST `/like/listMyLikedVideos` | `{}` -> `{videos[]}` | MySQL ✅ | 当前用户点赞过的视频列表。                                    |
| Service | `IsLiked/Like/Unlike/ListLikedVideos` | -                   | -                              | 数据库事件与 Redis 热度事件分别投递、分别兜底；作者通知由 API 内的 NotificationWorker 独立消费，不与点赞落库原子提交。 |

### 评论系统

#### 表设计

![image-20251226232506945](picture/评论表.png)

#### 相关方法

| 层级              | 方法/路由                | 输入 -> 输出                        | 存储(MySQL/Redis/MQ)           | 核心说明                                                     |
| ----------------- | ------------------------ | ----------------------------------- | ------------------------------ | ------------------------------------------------------------ |
| Handler           | POST `/comment/listAll`  | `{video_id}` -> `{comments[]}`      | MySQL ✅                        | 列出某视频最多 200 条评论，按 `created_at ASC` 排序。          |
| Handler           | POST `/comment/publish`  | `{video_id,content}` -> `{message}`        | MQ ✅(可选) / MySQL ✅ / Redis ✅ | 发布 `comment.events`（`comment.publish`）并触发 `popularity + 1`；内容中的 `@username` 会写提及通知。 |
| Handler           | POST `/comment/delete`   | `{comment_id}` -> `{}`              | MQ ✅(可选) / MySQL ✅ / Redis ✅ | 仅评论作者可删；发布 `comment.delete`，失败直接删库；当前不扣减热度。 |
| Service | `ListAll/Publish/Delete/NotifyMentions` | -                          | -                              | 评论写入与热度增量解耦到 MQ/Worker；提及通知直接写 `notifications` 表。 |

### 关注系统

#### 表设计

![image-20251226232538787](picture/关注表.png)

`socials(follower_id, vlogger_id)` 的联合唯一索引约束关注关系。每次实际插入或删除关系时，在同一个 MySQL 事务里原子增减目标账号的 `accounts.follower_count`。关注流读取和发布分发都读取该计数并按配置阈值分类。已有库在新版 API 启动时从关系表回填。部署顺序见 [README 的关注接口说明](README.md#关注-social)。

#### 相关方法

| 层级              | 方法/路由                                        | 输入 -> 输出                       | 存储(MySQL/MQ)       | 核心说明                                     |
| ----------------- | ------------------------------------------------ | ---------------------------------- | -------------------- | -------------------------------------------- |
| Handler           | POST `/social/follow`                            | `{vlogger_id}` -> `{}`             | MQ ✅(可选) / MySQL ✅ | JWT 保护；同步写关系和粉丝数，提交后发关注通知。               |
| Handler           | POST `/social/unfollow`                          | `{vlogger_id}` -> `{}`             | MySQL ✅              | 同步删除关系并更新粉丝数。                         |
| Handler           | POST `/social/getAllFollowers`                   | `{vlogger_id?}` -> `{followers[]}` | MySQL ✅              | vlogger_id 可空：默认当前登录账号。          |
| Handler           | POST `/social/getAllVloggers`                    | `{follower_id?}` -> `{vloggers[]}` | MySQL ✅              | follower_id 可空：默认当前登录账号。         |
| Handler           | POST `/social/getCounts`                         | `{}` -> `{follower_count,vlogger_count}` | MySQL ✅       | 当前登录用户的粉丝数与关注数。               |
| Service | `Follow/Unfollow/GetAllFollowers/GetAllVloggers/GetCounts` | -                         | -                    | 关注和取关同步提交 MySQL 事务；NotificationWorker 消费关注通知事件。 |

### Feed系统

#### 返回结构体设计，方便前端渲染。

![image-20251226232110997](picture/Feed返回表.png)

#### 相关方法

| 层级              | 方法/路由                                                    | 输入 -> 输出                                                 | 存储(MySQL/Redis) | 核心说明                                                     |
| ----------------- | ------------------------------------------------------------ | ------------------------------------------------------------ | ----------------- | ------------------------------------------------------------ |
| Handler           | POST `/feed/listLatest`                                      | `{limit,latest_time}` -> `{video_list[],next_time,has_more}`             | MySQL ✅ / Redis ✅ | 全局热时间线与冷数据拼接；`latest_time` 为毫秒游标，同毫秒视频存在漏页风险。             |
| Handler           | POST `/feed/listLikesCount`                                  | `{limit,likes_count_before,id_before}` -> `{video_list[],next_likes_count_before,next_id_before,has_more}` | MySQL ✅           | 按 `likes_count DESC,id DESC` 复合游标分页；实时点赞变化时不提供跨页快照。          |
| Handler           | POST `/feed/listByPopularity`                                | `{limit,as_of,offset,latest_popularity?,latest_before?,latest_id_before?}` -> `{video_list[],as_of,next_offset,next_latest_*,has_more}` | Redis ✅ / MySQL ✅ | 热榜优先 Redis ZSET（快照+offset）；Redis 不可用时回退 MySQL 复合游标。 |
| Handler           | POST `/feed/listByFollowing`                                 | `{limit,cursor?}` -> `{video_list[],next_cursor,has_more}`     | MySQL ✅ / Redis ✅ | 需要登录；普通作者 inbox 与大 V 作品列表归并，来源不足回源 MySQL；旧 latest_time 返回 400。                   |
| Handler           | POST `/feed/listByTag`                                       | `{tag_name,limit}` -> `{video_list}`                         | MySQL ✅           | 按发布时提取的 `#话题` 查询视频。                            |
| Service | `ListLatest/ListLikesCount/ListByPopularity/ListByFollowing/ListByTag/GetVideoByIDs` | - | - | `ListLatest` 使用 Redis `feed:global_timeline` 热时间线 + MySQL 冷数据拼接；视频实体使用 L1 本地缓存、L2 Redis、L3 MySQL。 |

### 私信系统

#### 相关方法

| 层级              | 方法/路由             | 输入 -> 输出                         | 存储(MySQL) | 核心说明                                      |
| ----------------- | --------------------- | ------------------------------------ | ----------- | --------------------------------------------- |
| Handler           | POST `/message/send`  | `{to_id,content}` -> `{message}`     | MySQL ✅     | JWT 保护；发送私信，内容去除首尾空白。        |
| Handler           | POST `/message/list`  | `{peer_id}` -> `{messages[]}`        | MySQL ✅     | JWT 保护；按当前用户与对端用户查询最近 50 条。 |
| Service | `Send/List`           | -                                    | -           | 当前为同步写入 MySQL，前端按时间正序渲染。    |

### 通知系统

#### 相关方法

| 层级              | 方法/路由                                      | 输入 -> 输出                         | 存储(MySQL/MQ/SSE) | 核心说明                                                   |
| ----------------- | ---------------------------------------------- | ------------------------------------ | ------------------ | ---------------------------------------------------------- |
| Handler           | GET `/notification/stream?token=<accessToken>` | SSE `data: Notification`             | SSE ✅              | 支持 query token 与 `Authorization: Bearer`；30 秒 keepalive。 |
| Handler           | POST `/notification/list`                      | `{}` -> `{notifications[]}`          | MySQL ✅            | 查询当前用户最近 50 条通知。                               |
| Handler           | POST `/notification/markRead`                  | `{id?}` -> `{message}`               | MySQL ✅            | 传 `id` 标记单条，省略 `id` 标记当前用户全部通知。          |
| Handler           | POST `/notification/unreadCount`               | `{}` -> `{count}`                    | MySQL ✅            | 当前用户未读通知计数。                                     |
| Worker            | `NotificationWorker`                           | MQ 事件 -> `notifications` + SSE Push | MQ ✅ / MySQL ✅ / SSE ✅ | 消费点赞、评论、关注事件，生成通知并推送在线连接。          |
| Service | `SSEHub/List/MarkRead/UnreadCount/Push`        | -                                    | -                  | `SSEHub` 在 API 进程内维护每个用户的连接通道。              |

### 当前运行边界

MySQL 是核心持久化依赖。API 在启动时探测 Redis，失败则关闭本次进程的缓存客户端；这种情况下不能仅靠 Redis 恢复自动重新启用缓存，需要重启进程。已有客户端运行期间的缓存未命中或部分故障可在支持回源的路径退回 MySQL。分片上传会话依赖 Redis，Redis 不可用时该能力不可用；普通文件上传仍走本地磁盘。RabbitMQ 不可用时点赞、评论可降级直写，关注和取关始终同步直写，视频发布仍可事务保存 Outbox，但异步索引与互动通知不会同步完成。

通知连接保存在 API 进程内的 SSEHub 中，通知落库与在线推送没有跨进程原子性；多 API 实例下，竞争消费事件的实例未必持有目标用户的连接，当前没有跨实例广播。评论提及直接写通知表，不经过该 Worker 的 SSE 推送；提及正则只覆盖 ASCII 单词字符。前端当前页面以私信轮询为主，SSE 接口不能等同于已实现完整通知中心。

### 各个模块的关系

![image-20251226232632102](picture/表关系.png)



### 关注流：推拉结合与完整性边界

普通作者发布时增量更新已就绪的粉丝收件箱，大 V 发布时只更新已就绪的作者作品索引，省去逐粉丝操作。读取时归并普通作者收件箱与各大 V 作品列表。Redis 保存近期候选索引，MySQL 保存完整数据，负责历史翻页与缓存不完整时的有界回源。

关注流展示当前关注作者的历史作品，按 `create_time DESC,id DESC` 排序。普通作者指粉丝数低于阈值的作者，大 V 指达到阈值的作者；阈值由 `feed.big_v_threshold` 配置，环境变量 `FEED_BIG_V_THRESHOLD` 可覆盖，默认 10000。

发布视频时，数据库事务写入视频、标签关系与 Outbox。API 内的 OutboxPoller 分别向时间线和关注流分发交换机投递，两路均收到 broker confirm 后才删除 Outbox；任一路失败会保留记录并重投，两路之间没有分布式事务。

FanoutConsumer 使用独立 channel/queue，避免粉丝分发阻塞全局时间线消费。FanoutWorker 从 MySQL 读取作者与原始发布时间，先尝试更新作者发件箱。普通作者还会每批处理 100 个粉丝，大 V 跳过逐粉丝操作。两种索引共用 Lua 规则，向已就绪的主索引追加并裁剪，保留 `:ready` 和原 TTL，重建期间也把增量写入 `:buffer`。读侧负责回填，并在访问时为粉丝收件箱续期。异步分发期间，已就绪的索引可能暂时缺少最新作品。主索引最多保留 1000 条，回填时设置 7 天 TTL。

读取时，将普通作者 inbox 与各大 V 作品列表按复合顺序进行堆归并，并按视频 ID 去重。缓存必须具有 `:ready` 标记、匹配当前作者集合的 `:scope`，且在游标之后能覆盖 `limit+1` 条候选；读取还会校验实体、作者与发布时间。不满足条件则该来源回源 MySQL；关注的大 V 超过 16 位时直接走单条关注关系 SQL。公共视频信息与查看者状态分离，返回前批量查询当前用户的 `is_liked`，不缓存含个人点赞状态的整页结果。

关注流每实例最多同时处理 32 个读取请求，查询与点赞状态补充共用 500ms 超时；后台 inbox 重建并发为 2。读取额度耗尽或查询超时返回 503，并带 `Retry-After: 1`。重建通过租约、临时增量区与 Lua 原子切换协调发布期间的新索引，但尚未实现重建与关注变更的版本隔离，也没有完整的大 V 身份迁移协议；作者跨越阈值切换身份时，旧来源应保留至新来源补齐；仅靠归并去重无法保证没有遗漏，这一迁移机制仍待完善。

第一页发送 `{"limit":12}`；续页将 `next_cursor` 原样传回：

```json
{"limit":12,"cursor":{"time":"2026-01-01T10:00:00.123456Z","id":102}}
```

时间保留数据库精度，不可从展示用的秒级 `create_time` 推导。多查一条判断 `has_more`，结束时 `next_cursor=null`。复合游标提供排序边界，不提供跨页快照；新增内容需要刷新首页，关注关系按每次请求读取时生效。分页细节见 [关注流分页说明](docs/following-feed-pagination.md)。

## Redis优化部分

下表列出逻辑 key；通过 `cache.Key` 生成的 key 在默认配置下带 `v1:` 前缀。锁以 `lock:` 加实体缓存完整 key 命名。

| 业务模块                | 数据类型 | Key 模式                                          | Value 内容                        | TTL（有效期） | 备注 / 高可用策略                                            |
| ----------------------- | -------- | ------------------------------------------------- | --------------------------------- | ------------- | ------------------------------------------------------------ |
| 鉴权 Token              | STRING   | `account:<accountID>`                             | `jwt_token`                       | 24h           | **自愈机制**：鉴权优先查 Redis；未命中/失败回退 MySQL 校验 `account.token`；通过后回填 Redis。 |
| Refresh Token           | STRING   | `account:<accountID>:refresh` / `refresh:<token>` | refresh token / accountID         | 当前期限的剩余时间 | 每次成功刷新更新期限与两条映射 TTL，DB 当前凭证和期限决定刷新资格；登出/改密时删除。                         |
| 分片上传会话            | STRING   | `chunk_upload:<uploadID>`                         | `ChunkUploadSession`（JSON）      | 24h           | 记录文件 hash、总分片数、已上传分片，用于断点续传。           |
| 分片上传索引            | STRING   | `chunk_upload_hash:<accountID>:<fileHash>`        | `uploadID`                        | 24h           | 同一用户同一文件 hash 可复用上传会话。                        |
| Feed 全局时间线         | ZSET     | `feed:global_timeline`                            | member=`videoID` score=`createTime(ms)` | 常驻/修剪 | Outbox + TimelineConsumer 写入；保留最近约 1000 条热数据。    |
| 关注流收件箱 | ZSET | `feed:inbox:<viewerID>` | 固定宽度 UTC 时间 + 补零视频 ID，score=0 | 7d，访问续期 | 普通作者候选索引，最多 1000 条；不存个人点赞状态。 |
| 作者作品索引 | ZSET | `feed:user_videos:<authorID>` | 同收件箱 member 格式 | 7d，首页回填时设定 | 已就绪时增量更新，读取时用于大 V 拉取。 |
| 关注流索引元数据 | STRING / ZSET | 索引 key 后缀 `:ready`、`:scope`、`:building`、`:buffer` | 窗口下界、作者集合、重建租约、期间新增索引 | ready/scope 为 7d；building/buffer 随租约 | 元数据与候选共同校验，缓存不足时回源，不以缓存尾部判断历史结束。 |
| 视频实体缓存 | STRING | `video:entity:<videoID>` | 公共 `Video`（JSON） | Feed 回填 1h；详情回填 5m | 两入口共用 key；Feed L1 本地缓存显式写入 TTL 5s，L2 Redis，L3 MySQL；详情用 2s 租约锁协调回填。 |
| 实时热榜窗              | ZSET     | `hot:video:1m:<yyyyMMddHHmm>`                     | member=`videoID` score=`热度增量` | 2h            | **滚动窗口**：按分钟分桶写入；用 `ZINCRBY` 更新热度，减少单 Key 竞争。 |
| 热榜快照                | ZSET     | `hot:video:merge:1m:<as_of>`                      | `ZUNIONSTORE` 合并结果            | 2m            | **聚合查询**：合并最近 60 个分钟窗生成快照；快照分页读取，保证分页一致性与稳定性。 |
| 接口限流计数            | STRING   | `feedsystem:ratelimit:<scope>:<subject>`          | 计数值                            | 窗口 TTL      | 登录 10次/分钟/IP；注册 5次/小时/IP；点赞 30次/分钟/账号；评论 10次/分钟/账号；关注 20次/分钟/账号。 |

详情的回源锁使用随机令牌，释放时校验所有权；抢锁失败短暂等待后仍可查库。Feed 实体回源与全局时间线重建使用进程内 `singleflight`，不属于跨实例分布式锁。写操作会清理共享 Redis 实体 key，但不会立即清理其他进程的 L1，缓存写入失败也不回滚数据库，因此仍存在短暂陈旧窗口。

## RabbitMQ优化部分

| 业务模块 | Exchange / RoutingKey                                 | 事件类型      | Payload（示例字段）                                 | 消费者（Worker）   | 失败/降级策略                                                |
| -------- | ----------------------------------------------------- | ------------- | --------------------------------------------------- | ------------------ | ------------------------------------------------------------ |
| 点赞     | `like.events` / `like.like` `like.unlike`             | 点赞/取消点赞 | `{account_id/user_id, video_id, ts}`                | `LikeWorker` / `NotificationWorker` | 发布失败：对失败目标降级直写（MySQL 或 Redis）；点赞成功给视频作者生成通知。 |
| 评论     | `comment.events` / `comment.publish` `comment.delete` | 发布/删除评论 | `{author_id, username, video_id, comment_id?, content?, ts}` | `CommentWorker` / `NotificationWorker` | 发布失败：降级直写 MySQL；热度增量事件失败则直接更新 Redis；评论成功给视频作者生成通知。 |
| 关注通知 | `social.events` / `social.follow` | 关注已提交 | `{event_id, action, follower_id, vlogger_id, occurred_at}` | `NotificationWorker` | 事件用于生成通知；发布失败只记日志，事务已提交。 |
| 热度增量 | `video.popularity.events` / `video.popularity.update` | 热度更新      | `{video_id, delta, reason, ts}`                     | `PopularityWorker` | `UpdatePopularity` 发布失败：直接更新 Redis 热榜；并触发详情缓存失效（如需要）。 |
| 时间线   | `video.timeline.events` / `video.timeline.publish`    | 新视频发布时间线 | `{event_id, video_id, create_time, occurred_at}` | `TimelineConsumer` | `Publish` 事务写 `outbox_msgs`；OutboxPoller 在时间线与分发两路确认后删除记录；TimelineConsumer 写全局时间线。 |
| 关注流分发 | `video.fanout.events` / `video.fanout.publish` | 视频发布分发 | `{event_id,video_id,create_time,occurred_at}` | API 内 FanoutConsumer/FanoutWorker | 与时间线分别确认；失败保留 Outbox，消费失败 Nack 重新入队，稳定 member 的 ZADD 支持状态幂等。 |
| 死信     | `dlx.events` / `#`                                    | 失败消息      | 原始消息                                           | DLX Queue          | 队列配置 DLX，但当前业务 Worker 本地重试 3 次后 ACK 丢弃，不保证失败消息进入死信队列；时间线/分发处理失败则重新入队。 |

### 消息重复投递与幂等边界

RabbitMQ 消费端可能因处理失败或 ACK 前中断而再次收到消息。幂等需要按写入目标判断：状态操作重复执行后可能收敛到同一结果；事件增量、插入记录和外部推送则可能重复生效。数据库事务能保证事务内多项写入一起提交或回滚，但不会自动识别重复事件，也不覆盖 Redis、RabbitMQ 或 SSE。

| 消费路径 | 当前重复消费依据 / 边界 | 已知影响 |
| --- | --- | --- |
| 点赞 `LikeWorker` | 点赞关系唯一键判断重复 like；unlike 以删除行数判断是否实际删除。点赞记录、`videos.likes_count` 与 MySQL `videos.popularity` 在一个事务内更新。 | 事务避免只写入部分数据库状态；唯一键/删除行数让关系状态重复处理不重复增减计数。Redis 热榜是独立的 `PopularityWorker` 事件路径。 |
| 评论发布 `CommentWorker` | 当前只创建评论；事件含 `event_id`，但 worker 未据此去重。 | 重复投递可能重复创建评论。评论 API 的 MQ 发布失败回退会事务写评论与 MySQL 累计热度，但这不覆盖异步 worker 的重复投递。 |
| 评论删除 `CommentWorker` | 删除已不存在的评论不会再产生删除效果。 | 当前消费端删除不同时调整计数或热度。 |
| 热度 `PopularityWorker` | 对 Redis 热榜执行增量，没有消费端事件去重。 | 同一事件重放会重复增减热榜分值。 |
| 时间线 `TimelineConsumer` | Redis ZSet 按视频 ID 执行 `ZAdd`，随后裁剪排名。 | 重复加入同一视频通常收敛；Outbox 发布成功但删除失败可能导致再次发布。 |
| 关注流分发 `FanoutWorker` | 按数据库原始时间和视频 ID 生成稳定 member，ZADD 重放收敛；Pipeline 批次不是事务。 | 部分粉丝写入成功后允许整批重试；不会产生重复 member，但不等同于完整迁移协议。 |
| 通知 `NotificationWorker` | 插入通知后推送 SSE；没有看到事件去重。 | 重复投递可能重复插入通知并重复推送。数据库事务不能把 SSE 推送纳入原子提交。 |

点赞的数据库事务修复了原先“关系记录先写成功、计数或热度更新失败，重试又因关系已存在而跳过”的部分成功路径。它不是所有消费者的通用幂等方案：评论、Redis 增量和通知还需要分别评估事件去重或可重复执行语义。上述风险是当前实现观察，不代表已决定具体改造方案。

子流程 B 的 Excalidraw 源文件由 `picture/点赞评论_异步落库_热度更新_降级.excalidraw` 维护，PNG 为从源文件导出的展示图。

# 整体架构

![image-20251230003301451](picture/整体架构.png)

# 流程图

## 整体流程图

![整体流程](picture/整体流程.png)

现有图片未覆盖新增的关注流分发、复合游标和共享实体缓存，阅读时以对应章节的当前实现为准。

## 核心子流程图

### 子流程 A：登录/鉴权/撤销 token

![登录_鉴权_撤销token](picture/登录_鉴权_撤销token.png)

### 子流程 B：点赞/评论 + 异步落库 + 热度更新 + 降级

![点赞评论_异步落库_热度更新_降级](picture/点赞评论_异步落库_热度更新_降级.png)

### 子流程 C：Feed 软鉴权 + 缓存/热榜 + 分页游标

![Feed 软鉴权_缓存热榜_分页游标](picture/Feed%20软鉴权_缓存热榜_分页游标.png)

# 亮点解析

| 维度       | 亮点名称                    | 技术实现与设计细节                                           | 业务价值与优势                                               |
| ---------- | --------------------------- | ------------------------------------------------------------ | ------------------------------------------------------------ |
| 缓存架构   | 鉴权缓存自愈机制            | 鉴权中间件优先查 Redis（`account:<accountID>`）；若失效/不可用则回退 MySQL 校验 `account.token`；通过后自动回填 Redis（自愈）。 | 兼顾高性能与鲁棒性：Redis 宕机不影响鉴权；恢复后可自动“热启动”缓存，降低 DB 压力。 |
| 缓存架构   | 双 Token 与撤销机制         | Access Token 15 分钟过期；Refresh Token 每次成功刷新续期 7 天，无总时长上限且不轮换凭证；服务端保存当前有效 token 与期限，登出、改密、改名会更新或清除 token 缓存与 DB 记录。 | 支持短期访问凭证、长期刷新凭证与服务端主动撤销，兼顾体验与安全。 |
| 缓存架构   | 分布式锁防击穿              | 视频详情使用 Redis `SETNX` 与令牌校验解锁；Feed 实体查询和时间线重建使用进程内 `singleflight` 合并请求，等待失败仍可回源。 | 避免热点 Key 过期瞬间大量并发回源，保护 MySQL，提升高峰期稳定性。 |
| 缓存架构   | Feed 冷热分离时间线         | 发布视频写本地 Outbox；异步投递 `video.timeline.events` 后写 Redis `feed:global_timeline`；查询推荐流时热数据走 Redis，冷数据回源 MySQL 拼接。 | 高并发浏览场景下减少最新流 DB 压力，并保证发布链路最终可达。 |
| 缓存架构   | 滑动窗口热榜快照            | 互动/热度按分钟写入 ZSET；查询时用 `ZUNIONSTORE` 聚合最近 N 个时间窗（如 60 分钟）生成“短期快照”并分页读取。 | 降低高频写 Key 竞争；利用快照保证分页一致性，减少“榜单抖动”。 |
| 缓存架构   | 主动失效一致性              | 点赞事务、评论同步兜底、视频统计更新及服务层删除等路径清理共享 `video:entity` key；Feed L1 仍按 TTL 过期。 | 缩短 Redis 实体陈旧时间；缓存清理为尽力而为，不承诺所有入口即时一致。 |
| 上传体验   | 分片上传与断点续传          | 前端按 5MB 分片上传，计算文件 MD5 与分片 MD5；后端 Redis 记录会话与已上传分片，完成后合并并清理临时文件。 | 大文件上传失败后可复用已上传分片，降低重传成本。              |
| 内容组织   | #话题标签                   | 发布视频时从标题与描述中提取 `#tag`，写入 `tags` 与 `video_tags`；Feed 提供 `/feed/listByTag` 查询。 | 支持按话题聚合内容，扩展搜索、推荐与运营入口。                |
| 实时互动   | SSE 通知推送                | 点赞、评论、关注事件经 `NotificationWorker` 写入 `notifications` 表并推送给在线用户；接口支持列表、未读计数、已读标记。 | 用户能实时感知互动事件，离线后仍可查看历史通知。              |
| 分页设计   | 双字段复合游标分页          | `/feed/listLikesCount` 使用 `likes_count_before + id_before` 作为复合游标（两者一起定位下一页）。 | 固定同赞数下的排序边界；实时计数变化仍可能导致跨页重复或遗漏。 |
| 分页设计   | 快照式稳定分页              | `/feed/listByPopularity` 首次请求生成 `as_of`（分钟级快照版本），后续分页携带相同 `as_of + offset`。 | 快照 TTL 内复用排序；过期重建或切换数据库累计热度排序时，不保证跨页一致。     |
| 安全鉴权   | 软硬鉴权兼容模式            | 提供 `JWTAuth`（强制拦截）与 `SoftJWTAuth`（可不带 token；带了必须合法，否则 401）。 | 既支持匿名浏览 Feed，又支持登录态个性化（如点赞/关注状态），体验与安全兼顾。 |
| 安全稳定   | Redis 限流                  | 使用 `INCR + PEXPIRE` 原子脚本实现窗口限流，覆盖登录、注册、点赞、评论、关注写接口。 | 降低暴力登录、刷赞、刷评论、频繁关注对系统的冲击。            |
| 系统稳定性 | 多级存储降级设计            | 账号校验与多种 Feed 查询支持 Redis 失败回源；启动时禁用的 Redis 客户端需重启启用，分片上传没有数据库会话兜底。 | 提高读取可用性；关注流限制并发与超时，避免故障时无限回源。     |
| 异步架构   | RabbitMQ 事件驱动解耦       | 使用 RabbitMQ topic exchanges：`like.events`、`comment.events`、`social.events`、`video.popularity.events`；点赞、评论和热度由 `cmd/worker` 内的对应 Worker 异步更新 MySQL/Redis；关注提交后通过 MQ 生成通知。 | 削峰填谷、降低接口响应时延；写扩散与热度计算解耦，提升吞吐与可维护性，便于后续扩展更多消费者（统计、风控等）。 |
| 异步架构   | Outbox 驱动发布索引        | `Publish` 事务内写 `videos` 与 `outbox_msgs`；OutboxPoller 向时间线与关注流分发两路投递，两路 broker confirm 后删除；失败保留重投。 | 避免视频记录已写入但时间线事件丢失的问题，提升最终一致性。   |
| 异步架构   | MQ 异常降级直写             | 点赞/评论：尝试同时发布“写 MySQL 的队列”+“写 Redis 热度队列”；任一发布失败则对失败目标降级为直写（MySQL 或 Redis）。`UpdatePopularity` 发布失败则直接更新 Redis。 | 降低发布失败对核心写入的影响；已入队事件仍可能消费失败，Redis 热度与通知不在数据库事务内。 |
| 工程交付   | Docker Compose 一键拉起     | `docker compose up -d --build` 同时拉起 MySQL、Redis、RabbitMQ、API、Worker、Frontend，并配置健康检查与 volume。 | 本地演示和部署入口统一，依赖健康状态明确。                   |
| 工程交付   | 脚本化一键启动与可拆分运行  | `./start.sh` 默认启动后端、Worker、前端、Redis、RabbitMQ；可用 `START_FRONTEND=0`、`START_WORKER=0`、`STOP_DOCKER=1` 等开关控制。 | 提升开发体验与部署灵活性，API/Worker 可独立伸缩。             |
| 工程质量   | 自动化基础设施              | 服务启动时执行 GORM `AutoMigrate` 自动同步账号、视频、互动、标签、私信、通知、Outbox 等表结构。 | 简化部署与迭代成本，保证 Schema 与模型一致。                  |
| 可观测性   | 健康检查与 pprof            | `GET /healthz` 提供 API 健康检查；本地 pprof 默认 API `localhost:6060`、Worker `localhost:6061`。 | 便于定位 CPU、内存、goroutine 等运行时问题。                  |


# 部署与验证

完整部署在根目录执行 `docker compose up -d --build`，包括 MySQL 8、Redis 7、RabbitMQ、API、独立 Worker 和 Nginx 前端。前端端口 5173、API 8080，MySQL 映射到宿主机 3307；媒体通过 `backend_uploads` volume 持久化。`GET /healthz` 当前只返回进程响应状态，不检查数据库、缓存或消息队列是否健康。

本地联调先执行 `docker compose up -d mysql redis rabbitmq`，再在 `backend/` 的独立终端分别执行：

```sh
env CONFIG_PATH=configs/config.compose-local.yaml go run ./cmd
env CONFIG_PATH=configs/config.compose-local.yaml go run ./cmd/worker
```

在仓库根目录启动前端：

```sh
npm --prefix frontend ci
npm --prefix frontend run dev
```

配置以 `backend/internal/config/loadconfig.go` 为准，支持 YAML 与环境变量覆盖；本地 Compose 配置使用宿主机 MySQL 3307，容器内配置使用服务名及 3306。JWT 密钥从 `JWT_SECRET` 读取，环境参考见 [.env.example](.env.example)。本地 pprof 可由配置启停，API/Worker 默认分别监听 `localhost:6060` / `localhost:6061`。详细运行说明见 [README](README.md)。

后端代码修改后在 `backend/` 执行 `gofmt`、`go vet ./...` 和 `go test -race -count=1 ./...`；前端在根目录执行 `npm --prefix frontend run format:check`、`npm --prefix frontend test`、`npm --prefix frontend run build`。CI 当前执行后端 vet/race 测试与前端构建，使用 Go 1.24.x、Node.js 22；本地推荐和 Docker 构建使用 Node.js 24。文档修改检查差异与引用路径即可。

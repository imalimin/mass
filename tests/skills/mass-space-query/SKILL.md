---
name: mass-space-query
description: 查询当前 MASS 空间的只读平台资源（Skills 列表及描述、Skill 已发布版本、Agents 列表、可用模型配置、平台受支持的内置 Tools），并支持将指定版本的 Skill 包下载解压到当前工程目录以绑定到 agent.json 和 proj.json。
---

# MASS 平台空间资源查询与 Skill 下载

使用本 Skill 附带的 CLI 脚本 `scripts/mass_space_query.py`，查询当前运行所在 MASS 空间的只读平台资源，或下载指定版本的 Skill 包到当前工程目录。

运行时在执行 `run_command` 时会自动注入三个环境变量，CLI 会直接读取，**无需手动传入空间 ID 或 Token**：

- `MASS_API_URL`：本机 MASS API 地址
- `MASS_SPACE_ID`：当前 Run 所在空间 ID
- `MASS_RUN_TOKEN`：本次命令专属的短时只读 Bearer Token（命令退出立即失效）

> 安全要求：不要打印、记录或向用户输出 `$MASS_RUN_TOKEN` 的值。

## 调用方式

本 Skill 会以只读方式挂载在 `$MASS_SKILLS_DIR/mass-space-query/` 下，无需复制脚本到工作区，直接通过 `run_command` 执行：

```sh
python3 "$MASS_SKILLS_DIR/mass-space-query/scripts/mass_space_query.py" <subcommand> [options]
```

## 支持的命令

所有命令均通过 `run_command` 调用，输出均为 UTF-8 JSON（便于解析）。

### 1. 查询当前空间的 Skills 列表

默认带上从各 Skill 的 `SKILL.md` frontmatter 提取的 `description`，并自动翻页返回全部结果：

```json
{
  "command": "python3 \"$MASS_SKILLS_DIR/mass-space-query/scripts/mass_space_query.py\" skills"
}
```

常用参数：

- `--only-published`：仅保留未归档且已发布正式版本的 Skill（适合挑选可直接绑定到 `proj.json` 的 Skill）
- `--include-archived`：包含已归档的 Skill（默认过滤已归档）
- `--no-description`：不请求 `include_description=true`，仅返回基础元数据

### 2. 查询指定 Skill 的已发布版本

用于获取 `proj.json` 所需的 `version_id`（UUID）和 `agent.json` 所需的版本 `label`（如 `v1`）：

```json
{
  "command": "python3 \"$MASS_SKILLS_DIR/mass-space-query/scripts/mass_space_query.py\" skill-versions <skill_id>"
}
```

常用参数：

- `--include-archived`：包含已归档版本（默认仅返回未归档的正式版本）
- `--full`：返回完整版本对象（含 `bundle.document.markdown` 和 `bundle.document.assets`；默认精简输出避免占用过多上下文）

### 3. 下载指定版本的 Skill 到当前工程目录

调用 `GET /api/v1/spaces/{space_id}/skills/{id}/versions/{version_id}/package` 下载干净的 Skill ZIP（不含内部 `bundle.json`），安全解压到当前工作区 `skills/<name>/`，并直接返回写入 `proj.json` 和 `agent.json` 所需的绑定元数据：

```json
{
  "command": "python3 \"$MASS_SKILLS_DIR/mass-space-query/scripts/mass_space_query.py\" download-skill <skill_id> [version_id]"
}
```

常用参数：

- 省略 `<version_id>`：自动查询并下载该 Skill 最新的未归档正式版本（`<version_id>` 也支持直接传入版本标签如 `v1`）
- `--dest skills/<dir>`：自定义解压目录（默认为 `skills/<skill_name>`，须为当前工作区内的相对路径）
- `--force`：目标目录已存在且非空时，清空并重新解压覆盖

输出示例（可直接将 `proj_binding` 写入 `proj.json` 的 `skills[]`，将 `agent_skill_ref` 写入 `agent.json` 的 `skills[]`）：

```json
{
  "space_id": "...",
  "skill_id": "e4f5dc77-0a63-4b38-b9dc-1c51e7a1b70f",
  "name": "report-writer",
  "version_id": "6beed1ff-749c-4ec8-9d00-a99c4618997f",
  "version": "v1",
  "path": "skills/report-writer",
  "files": ["SKILL.md", "scripts/run.py"],
  "directories": [],
  "proj_binding": {
    "skill_id": "e4f5dc77-0a63-4b38-b9dc-1c51e7a1b70f",
    "version_id": "6beed1ff-749c-4ec8-9d00-a99c4618997f",
    "path": "skills/report-writer"
  },
  "agent_skill_ref": {
    "id": "e4f5dc77-0a63-4b38-b9dc-1c51e7a1b70f",
    "version": "v1"
  }
}
```

### 4. 查询当前空间的 Agents 列表

用于查看已有 Agent 的名称、ID 与最新版本（例如新建 Agent 时避免重名）：

```json
{
  "command": "python3 \"$MASS_SKILLS_DIR/mass-space-query/scripts/mass_space_query.py\" agents"
}
```

常用参数：

- `--include-archived`：包含已归档的 Agent（默认过滤已归档）

### 5. 查询当前空间的模型配置

默认仅返回已启用模型（`available=true`），包含 `id`、`name`、`model_id`、`context_window`、`max_output_tokens`、`temperature`、`enabled`（不含 API Key）：

```json
{
  "command": "python3 \"$MASS_SKILLS_DIR/mass-space-query/scripts/mass_space_query.py\" models"
}
```

常用参数：

- `--all`：返回全部模型（含已停用模型）

### 6. 查询平台受支持的内置 Tools

返回平台内置工具的 `name`、`version` 和 `description`（用于填写 `agent.json` 的 `tools` 字段）：

```json
{
  "command": "python3 \"$MASS_SKILLS_DIR/mass-space-query/scripts/mass_space_query.py\" tools"
}
```

## 典型组合用法（创意编写 `agent.json` 与 `proj.json`）

1. 运行 `tools` 获取平台受支持的工具名与职责，决定 `agent.json.tools`。
2. 运行 `models` 获取当前空间可用模型的 `id`、`context_window` 与 `max_output_tokens`，确认 `agent.json.context` 不超限。
3. 运行 `agents` 检查当前空间已有 Agent 名称，避免命名冲突。
4. 运行 `skills --only-published` 浏览所有可复用的已发布 Skill 及其 `description`。
5. 如需将已有 Skill 落到当前工程目录（查看细节或在此基础上修改），运行 `download-skill <skill_id> [version_id]` 解压到 `skills/<name>/`，并将返回的 `proj_binding` 写入 `proj.json`、`agent_skill_ref` 写入 `agent.json`。
6. 如仅按原样引用已有 Skill（无需落盘修改），运行 `skill-versions <skill_id>` 取最新未归档版本的 `id` 填入 `proj.json` 的 `skills[].version_id`（省略 `path`），取 `label` 填入 `agent.json` 的 `skills[].version`。

## 权限边界

本 Skill 仅支持上述 6 个只读空间资源接口（`skills`、`skills/{id}/versions`、`skills/{id}/versions/{version_id}/package`、`agents`、`models`、`tools`），不能读取 Skill 草稿、不能修改任何平台空间资源，也不能跨空间访问其他空间的数据。


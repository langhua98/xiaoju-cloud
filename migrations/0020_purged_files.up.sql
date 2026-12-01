-- 永久删除的文件（见 internal/meta/purged.go）：存储端（Telegram 频道）里的分块不删，
-- 只把文件记录（含包裹后的文件密钥）和分块位置挪到这里。目录里看不到，需要时可以恢复。
-- 原因：Telegram 只让 Bot 删 48 小时以内的消息；William 也要删掉以后还能找回来。
CREATE TABLE purged_files (
    id        uuid PRIMARY KEY,
    user_id   uuid NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    name      text NOT NULL,
    path      text NOT NULL,                  -- 删除时在哪个文件夹
    size      bigint NOT NULL,
    mime      text NOT NULL DEFAULT '',
    purged_at timestamptz NOT NULL DEFAULT now(),
    file      jsonb NOT NULL,                 -- files 的整行
    parts     jsonb NOT NULL DEFAULT '[]'     -- file_parts 的各行
);
CREATE INDEX purged_files_user_idx ON purged_files (user_id, purged_at DESC);

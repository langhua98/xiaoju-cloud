-- 自动标签（见 internal/tags）：上传后按文件自带的信息打——类型、拍摄地（照片、视频的 GPS，离线换成地名）、设备、来源。
-- 不识别图片内容，照片不交给任何外部服务。全盘搜索同时搜文件名和标签。标签随时可以重新生成，不属于需要备份的数据。
CREATE TABLE file_tags (
    file_id    uuid NOT NULL REFERENCES files (id) ON DELETE CASCADE,
    tag        text NOT NULL,
    kind       text NOT NULL, -- type | place | device | source
    pos        smallint NOT NULL DEFAULT 0, -- 打标签时的先后（国家、省、城市）
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (file_id, tag)
);

-- 标签是哪一版规则打的：0 是还没打，服务启动后在后台补（BackfillTags）；规则改了加版本号就会重打一遍。
ALTER TABLE files ADD COLUMN tags_version smallint NOT NULL DEFAULT 0;

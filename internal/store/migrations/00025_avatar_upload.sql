-- +goose Up

-- 头像直传的票据登记。客户端直传 OSS 的正式 key，OSS 回调时按 id 核对、登记头像。
-- 回调失败留下的对象（状态停在 pending、过了 expires_at）目前只记录、不自动删。
CREATE TABLE avatar_upload (
    id             text        PRIMARY KEY,
    application_id uuid        NOT NULL REFERENCES application(id) ON DELETE CASCADE,
    user_id        uuid        NOT NULL REFERENCES app_user(id) ON DELETE CASCADE,
    object_key     text        NOT NULL,
    content_type   text        NOT NULL,
    claim_size     bigint      NOT NULL,
    max_bytes      bigint      NOT NULL,
    status         text        NOT NULL DEFAULT 'pending',
    size           bigint      NOT NULL DEFAULT 0,
    result         text        NOT NULL DEFAULT '',
    error_code     text        NOT NULL DEFAULT '',
    error_msg      text        NOT NULL DEFAULT '',
    created_at     timestamptz NOT NULL DEFAULT now(),
    expires_at     timestamptz NOT NULL,
    updated_at     timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX avatar_upload_pending_idx ON avatar_upload (expires_at) WHERE status = 'pending';
CREATE INDEX avatar_upload_user_idx ON avatar_upload (user_id);

-- +goose Down
DROP TABLE avatar_upload;

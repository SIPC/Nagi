-- 节点页和概览共用的显示列偏好，每个成员各自保存。空表示全部显示。
CREATE TABLE user_node_columns (
    user_id INTEGER PRIMARY KEY REFERENCES users (id) ON DELETE CASCADE,
    hidden TEXT NOT NULL DEFAULT ''
);

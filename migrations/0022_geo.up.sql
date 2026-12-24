-- 照片、视频的拍摄坐标（EXIF / QuickTime 里的 GPS，度；南纬、西经为负），App「地图看照片」用。没有定位的为空。
ALTER TABLE files ADD COLUMN lat double precision;
ALTER TABLE files ADD COLUMN lon double precision;

-- 之前打标签时读过坐标，但只存了地名：有地点标签的重打一遍，把坐标补上（BackfillTags，服务启动后在后台跑）。
-- 原来的标签留着，补的过程中搜索不受影响。
UPDATE files SET tags_version = 0
WHERE id IN (SELECT file_id FROM file_tags WHERE kind = 'place');

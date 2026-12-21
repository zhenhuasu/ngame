-- 初始化数据库与业务账号。表结构由各服务启动时的 gorm AutoMigrate 创建。
CREATE DATABASE IF NOT EXISTS ngame
  DEFAULT CHARACTER SET utf8mb4
  COLLATE utf8mb4_unicode_ci;

-- 业务账号：与 deploy/k8s/configmap 中的连接串保持一致。
CREATE USER IF NOT EXISTS 'ngame'@'%' IDENTIFIED BY 'ngame';
GRANT ALL PRIVILEGES ON ngame.* TO 'ngame'@'%';
FLUSH PRIVILEGES;

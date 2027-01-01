-- 初始化数据库与业务账号。schema 唯一真源为 deploy/sql/schema/*.sql（存量升级执行 deploy/sql/migrations/*.sql）；
-- 服务仅在显式配置 mysql.auto_migrate=true 时启动执行 AutoMigrate，未配置默认关闭（false）。
CREATE DATABASE IF NOT EXISTS ngame
  DEFAULT CHARACTER SET utf8mb4
  COLLATE utf8mb4_unicode_ci;

-- 业务账号：与 deploy/k8s/configmap 中的连接串保持一致。
CREATE USER IF NOT EXISTS 'ngame'@'%' IDENTIFIED BY 'ngame';
GRANT ALL PRIVILEGES ON ngame.* TO 'ngame'@'%';
FLUSH PRIVILEGES;

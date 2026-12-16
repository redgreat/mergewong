package migrations

import (
	"fmt"
	"log"

	"github.com/redgreat/mergewong/internal/models"
	"github.com/redgreat/mergewong/internal/utils"
	"gorm.io/gorm"
)

// Migrator 数据库迁移器
type Migrator struct{}

// Run 执行所有迁移任务
func (m *Migrator) Run(db *gorm.DB) error {
	log.Println("========================================")
	log.Println("开始数据库初始化和迁移")
	log.Println("========================================")

	// 1. 检查数据库连接
	if err := m.checkConnection(db); err != nil {
		return fmt.Errorf("数据库连接检查失败: %w", err)
	}

	// 2. 自动迁移表结构
	if err := m.migrateUserRoles(db); err != nil {
		return fmt.Errorf("用户角色迁移失败: %w", err)
	}
	if err := m.migrateSchema(db); err != nil {
		return fmt.Errorf("表结构迁移失败: %w", err)
	}
	if db.Dialector.Name() == "postgres" {
		if err := db.Exec("ALTER TABLE sync_tasks DROP CONSTRAINT IF EXISTS ck_sync_tasks_sync_type").Error; err != nil {
			return err
		}
		if err := db.Exec("ALTER TABLE sync_tasks ADD CONSTRAINT ck_sync_tasks_sync_type CHECK (sync_type IN ('full', 'cdc', 'full_cdc', 'incremental'))").Error; err != nil {
			return err
		}
	}
	if err := db.Model(&models.SyncTask{}).Where("sync_type = ?", "incremental").Updates(map[string]interface{}{
		"sync_type": "full_cdc", "schedule_type": "manual", "status": 0, "validation_status": "pending",
	}).Error; err != nil {
		return fmt.Errorf("旧增量任务迁移失败: %w", err)
	}
	if db.Dialector.Name() == "postgres" {
		if err := db.Exec("ALTER TABLE sync_tasks DROP CONSTRAINT IF EXISTS ck_sync_tasks_sync_type").Error; err != nil {
			return err
		}
		if err := db.Exec("ALTER TABLE sync_tasks ADD CONSTRAINT ck_sync_tasks_sync_type CHECK (sync_type IN ('full', 'cdc', 'full_cdc'))").Error; err != nil {
			return err
		}
	}

	// 3. 初始化基础数据
	if err := m.initializeData(db); err != nil {
		return fmt.Errorf("基础数据初始化失败: %w", err)
	}
	if err := m.ensureUserMCPKeys(db); err != nil {
		return fmt.Errorf("MCP 密钥初始化失败: %w", err)
	}

	log.Println("========================================")
	log.Println("数据库初始化和迁移完成")
	log.Println("========================================")
	return nil
}

func (m *Migrator) migrateUserRoles(db *gorm.DB) error {
	if db.Dialector.Name() != "postgres" || !db.Migrator().HasTable(&models.User{}) {
		return nil
	}
	if err := db.Exec("UPDATE users SET role = 'viewer' WHERE role = 'user'").Error; err != nil {
		return err
	}
	if err := db.Exec("ALTER TABLE users DROP CONSTRAINT IF EXISTS ck_users_role").Error; err != nil {
		return err
	}
	return db.Exec("ALTER TABLE users ADD CONSTRAINT ck_users_role CHECK (role IN ('admin', 'viewer'))").Error
}

// checkConnection 检查数据库连接
func (m *Migrator) checkConnection(db *gorm.DB) error {
	log.Println("[1/3] 检查数据库连接...")

	sqlDB, err := db.DB()
	if err != nil {
		return err
	}

	if err := sqlDB.Ping(); err != nil {
		return err
	}

	// 获取数据库统计信息
	stats := sqlDB.Stats()
	log.Printf("  ✓ 数据库连接正常")
	log.Printf("  ✓ 最大打开连接: %d", stats.MaxOpenConnections)
	log.Printf("  ✓ 当前打开连接: %d", stats.OpenConnections)
	log.Printf("  ✓ 空闲连接: %d", stats.Idle)

	return nil
}

// migrateSchema 迁移表结构
func (m *Migrator) migrateSchema(db *gorm.DB) error {
	log.Println("[2/3] 迁移数据库表结构...")

	if err := m.normalizeXAPreparedSchema(db); err != nil {
		return err
	}

	// 定义所有需要迁移的模型
	modelList := []interface{}{
		&models.User{},
		&models.DatabaseConnection{},
		&models.AlertChannel{},
		&models.SyncTask{},
		&models.SyncTaskTable{},
		&models.SyncCheckpoint{},
		&models.SyncSnapshotShardCheckpoint{},
		&models.SyncCDCCheckpoint{},
		&models.SyncXAPreparedTransaction{},
		&models.SyncLog{},
		&models.TaskAlertState{},
		&models.ServerMonitorSetting{},
		&models.SyncRepairJob{},
		&models.SyncRepairDiff{},
	}

	// 执行自动迁移
	for _, model := range modelList {
		modelName := fmt.Sprintf("%T", model)
		log.Printf("  - 正在迁移: %s", modelName)

		if err := db.AutoMigrate(model); err != nil {
			return fmt.Errorf("迁移 %s 失败: %w", modelName, err)
		}
	}

	// 删除 database_connections.status 废弃列（向后兼容，列不存在时跳过）
	conn := &models.DatabaseConnection{}
	if db.Migrator().HasColumn(conn, "status") {
		if err := db.Migrator().DropColumn(conn, "status"); err != nil {
			log.Printf("  - 删除 database_connections.status 列失败（已忽略）: %v", err)
		} else {
			log.Println("  - 已删除 database_connections.status 废弃列")
		}
	}

	log.Println("  ✓ 所有表结构迁移完成")
	return nil
}

func (m *Migrator) normalizeXAPreparedSchema(db *gorm.DB) error {
	tableName := (&models.SyncXAPreparedTransaction{}).TableName()
	if !db.Migrator().HasTable(tableName) {
		return nil
	}
	switch db.Dialector.Name() {
	case "postgres":
		if err := db.Exec(`
DO $$
BEGIN
	IF EXISTS (
		SELECT 1 FROM information_schema.columns
		WHERE table_name = 'sync_xa_prepared_transactions' AND column_name = 'x_id_key'
	) AND NOT EXISTS (
		SELECT 1 FROM information_schema.columns
		WHERE table_name = 'sync_xa_prepared_transactions' AND column_name = 'xid_key'
	) THEN
		ALTER TABLE sync_xa_prepared_transactions RENAME COLUMN x_id_key TO xid_key;
	END IF;
END $$;`).Error; err != nil {
			return err
		}
	case "mysql":
		if db.Migrator().HasColumn(tableName, "x_id_key") && !db.Migrator().HasColumn(tableName, "xid_key") {
			if err := db.Exec("ALTER TABLE sync_xa_prepared_transactions CHANGE COLUMN x_id_key xid_key varchar(255) NOT NULL").Error; err != nil {
				return err
			}
		}
	}
	return nil
}

// initializeData 初始化基础数据
func (m *Migrator) initializeData(db *gorm.DB) error {
	log.Println("[3/3] 初始化基础数据...")

	// 初始化管理员账户
	if err := m.initAdminUser(db); err != nil {
		return err
	}

	log.Println("  ✓ 基础数据初始化完成")
	return nil
}

func (m *Migrator) ensureUserMCPKeys(db *gorm.DB) error {
	var users []models.User
	if err := db.Unscoped().Select("id", "mcp_key").Find(&users).Error; err != nil {
		return err
	}
	generated := 0
	hashed := 0
	for _, user := range users {
		stored := user.MCPKey
		next := stored
		if stored == "" {
			key, err := utils.NewMCPKey()
			if err != nil {
				return err
			}
			next = utils.HashMCPKey(key)
			generated++
		} else if utils.IsMCPKeyFormat(stored) {
			next = utils.HashMCPKey(stored)
			hashed++
		} else if len(stored) != 64 {
			key, err := utils.NewMCPKey()
			if err != nil {
				return err
			}
			next = utils.HashMCPKey(key)
			generated++
		}
		if next != stored {
			if err := db.Unscoped().Model(&models.User{}).Where("id = ?", user.ID).Update("mcp_key", next).Error; err != nil {
				return err
			}
		}
	}
	if generated > 0 {
		log.Printf("  - 已为 %d 个用户生成 MCP 密钥", generated)
	}
	if hashed > 0 {
		log.Printf("  - 已将 %d 个 MCP 密钥迁移为哈希存储；已分发的密钥仍可继续使用", hashed)
	}
	switch db.Dialector.Name() {
	case "mysql":
		var count int64
		if err := db.Raw("SELECT COUNT(*) FROM information_schema.statistics WHERE table_schema = DATABASE() AND table_name = 'users' AND index_name = 'idx_users_mcp_key'").Scan(&count).Error; err != nil {
			return err
		}
		if count == 0 {
			return db.Exec("CREATE UNIQUE INDEX idx_users_mcp_key ON users (mcp_key)").Error
		}
		return nil
	case "sqlserver":
		return db.Exec("IF NOT EXISTS (SELECT 1 FROM sys.indexes WHERE name = 'idx_users_mcp_key' AND object_id = OBJECT_ID('users')) CREATE UNIQUE INDEX idx_users_mcp_key ON users (mcp_key)").Error
	default:
		return db.Exec("CREATE UNIQUE INDEX IF NOT EXISTS idx_users_mcp_key ON users (mcp_key)").Error
	}
}

// initAdminUser 初始化管理员账户
func (m *Migrator) initAdminUser(db *gorm.DB) error {
	// 检查是否已有管理员账户
	var count int64
	if err := db.Model(&models.User{}).Where("role = ?", "admin").Count(&count).Error; err != nil {
		return err
	}

	if count > 0 {
		log.Printf("  - 管理员账户已存在 (%d 个)，跳过创建", count)
		return nil
	}

	log.Println("  - 创建默认管理员账户...")

	// 创建默认管理员
	// 用户名: admin
	// 密码: admin123
	hashedPassword, err := utils.HashPassword("admin123")
	if err != nil {
		return fmt.Errorf("密码加密失败: %w", err)
	}
	mcpKey, err := utils.NewMCPKey()
	if err != nil {
		return fmt.Errorf("生成 MCP 密钥失败: %w", err)
	}

	admin := models.User{
		Username: "admin",
		Password: hashedPassword,
		Email:    "admin@apiwong.com",
		Role:     "admin",
		Status:   1,
		MCPKey:   utils.HashMCPKey(mcpKey),
	}

	if err := db.Create(&admin).Error; err != nil {
		return fmt.Errorf("创建管理员账户失败: %w", err)
	}

	log.Println("  ✓ 默认管理员账户创建成功")
	log.Println("    用户名: admin")
	log.Println("    密码: admin123")
	log.Println("    ⚠️  请在首次登录后立即修改密码！")

	return nil
}

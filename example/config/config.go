package config

import (
	"fmt"
	"net"
	"os"
	"strconv"
	"time"

	"github.com/go-sql-driver/mysql"
)

type Config struct {
	MySQL MySQL
}

func NewConfig() (Config, error) {
	port, err := strconv.Atoi(envOr("REWINDLY_TEST_MYSQL_PORT", "3306"))
	if err != nil || port < 1 || port > 65535 {
		return Config{}, fmt.Errorf("REWINDLY_TEST_MYSQL_PORT must be between 1 and 65535")
	}

	return Config{MySQL: MySQL{
		Database: envOr("REWINDLY_TEST_MYSQL_DATABASE", "rewindly_example_test"),
		Host:     envOr("REWINDLY_TEST_MYSQL_HOST", "127.0.0.1"),
		Port:     port,
		User:     envOr("REWINDLY_TEST_MYSQL_USER", "root"),
		Password: os.Getenv("REWINDLY_TEST_MYSQL_PASSWORD"),
	}}, nil
}

type MySQL struct {
	Database string
	Host     string
	Port     int
	User     string
	Password string
}

func (m MySQL) ToConfig() mysql.Config {
	config := mysql.NewConfig()
	config.Addr = net.JoinHostPort(m.Host, strconv.Itoa(m.Port))
	config.DBName = m.Database
	config.Net = "tcp"
	config.User = m.User
	config.Passwd = m.Password
	config.ParseTime = true

	config.Timeout = 5 * time.Second
	config.ReadTimeout = 10 * time.Second
	config.WriteTimeout = 10 * time.Second

	return *config
}

func envOr(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}

	return fallback
}

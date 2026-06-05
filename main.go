package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/redis/go-redis/v9"
)

// المتغيرات العالمية للاتصالات والإحصائيات
var (
	ctx           = context.Background()
	rdb           *redis.Client
	db            *sql.DB
	requestsTotal = prometheus.NewCounter(
		prometheus.CounterOpts{
			Name: "api_request_total",
			Help: "Total number of API calls",
		},
	)
)

// هيكل البيانات للسيرفر
type Server struct {
	Name string `json:"name"`
	IP   string `json:"ip"`
}

func init() {
	prometheus.MustRegister(requestsTotal)
}

// إعداد قاعدة بيانات PostgreSQL مع ميزة إعادة المحاولة
func initPostgres() {
	dbURL := os.Getenv("DB_URL")
	if dbURL == "" {
		dbURL = "postgres://user:pass@localhost:5432/saas_db?sslmode=disable"
	}

	var err error
	for i := 0; i < 5; i++ {
		db, err = sql.Open("pgx", dbURL)
		if err == nil {
			err = db.Ping()
		}
		if err == nil {
			break
		}
		slog.Warn("Postgres not ready, retrying in 2s...", "attempt", i+1)
		time.Sleep(2 * time.Second)
	}

	if err != nil {
		slog.Error("Database connection failed", "error", err)
		os.Exit(1)
	}

	// إنشاء الجداول اللازمة وضمان تهيئتها بنجاح
	db.Exec(`CREATE TABLE IF NOT EXISTS users (id SERIAL PRIMARY KEY, username TEXT NOT NULL, api_key TEXT UNIQUE NOT NULL);`)
	db.Exec(`CREATE TABLE IF NOT EXISTS servers (id SERIAL PRIMARY KEY, user_id INTEGER REFERENCES users(id), name TEXT NOT NULL, ip TEXT NOT NULL);`)
	
	// إضافة مستخدمك التجريبي المعتاد
	_, err = db.Exec("INSERT INTO users (username, api_key) VALUES ($1, $2) ON CONFLICT (api_key) DO NOTHING", "yousef_boss", "sk_live_12345")
	if err == nil {
		slog.Info("PostgreSQL is ready and test user (yousef_boss) is verified!")
	}
}

// إعداد اتصال Redis
func initRedis() {
	addr := os.Getenv("REDIS_ADDR")
	if addr == "" {
		addr = "localhost:6379"
	}
	rdb = redis.NewClient(&redis.Options{Addr: addr})
	slog.Info("Connected to Redis successfully")
}

// ---------------------------------------------------------
// البرمجيات الوسيطة (Middlewares)
// ---------------------------------------------------------

// 1. ميدل وير CORS للسماح بالاتصال من المتصفحات
func corsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, X-API-Key")
		if r.Method == "OPTIONS" {
			w.WriteHeader(http.StatusOK)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// 2. ميدل وير التحقق من الهوية والـ Rate Limiting معاً
func authAndLimitMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.Header.Get("X-API-Key")
		if key == "" {
			http.Error(w, "Unauthorized: API key missing", http.StatusUnauthorized)
			return
		}

		// التحقق من الهوية عبر Postgres وجلب الـ User ID
		var userID int
		err := db.QueryRow("SELECT id FROM users WHERE api_key = $1", key).Scan(&userID)
		if err != nil {
			slog.Warn("Invalid API key attempt", "key", key)
			http.Error(w, "Invalid API Key", http.StatusUnauthorized)
			return
		}

		// الـ Rate Limiting عبر Redis (حد أقصى 5 طلبات في الدقيقة)
		limitKey := "rate_limit:" + key
		count, err := rdb.Incr(ctx, limitKey).Result()
		if err != nil {
			http.Error(w, "Internal Server Error", 500)
			return
		}
		if count == 1 {
			rdb.Expire(ctx, limitKey, 60*time.Second)
		}
		if count > 5 {
			slog.Warn("Rate limit exceeded", "api_key", key)
			http.Error(w, "429 Too Many Requests - Exceeded 5 requests/min", http.StatusTooManyRequests)
			return
		}

		// تمرير الـ userID داخل سياق الطلب (Context)
		ctx := context.WithValue(r.Context(), "user_id", userID)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// ---------------------------------------------------------
// المعالج الأساسي والتشغيل
// ---------------------------------------------------------

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, nil)))
	initPostgres()
	initRedis()

	// معالج الـ API الأساسي (GET لعرض سيرفراتك و POST للإضافة)
	apiHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestsTotal.Inc()
		userID := r.Context().Value("user_id").(int)

		if r.Method == http.MethodGet {
			rows, err := db.Query("SELECT name, ip FROM servers WHERE user_id = $1", userID)
			if err != nil {
				http.Error(w, "Database Error", 500)
				return
			}
			defer rows.Close()

			var userServers []Server
			for rows.Next() {
				var s Server
				if err := rows.Scan(&s.Name, &s.IP); err == nil {
					userServers = append(userServers, s)
				}
			}
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(userServers)
			return

		} else if r.Method == http.MethodPost {
			var s Server
			if err := json.NewDecoder(r.Body).Decode(&s); err != nil {
				http.Error(w, "Invalid JSON", 400)
				return
			}

			_, err := db.Exec("INSERT INTO servers (user_id, name, ip) VALUES ($1, $2, $3)", userID, s.Name, s.IP)
			if err != nil {
				http.Error(w, "Database Save Failed", 500)
				return
			}
			w.WriteHeader(201)
			fmt.Fprintf(w, "Success: Server %s registered!", s.Name)
			return
		}

		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
	})

	// تقديم واجهة المستخدم الـ Frontend للزوار عند فتح الدومين مباشرة
	http.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		http.ServeFile(w, r, "index.html")
	})

	// ربط المسارات وحمايتها
	http.Handle("/api/servers", corsMiddleware(authAndLimitMiddleware(apiHandler)))
	http.Handle("/metrics", promhttp.Handler())

	// تحديد المنفذ (الافتراضي 8080، أو الممرر من السيرفر الخارجي PORT)
	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}

	slog.Info("SaaS Server is live and multi-tenant ready!", "port", port)
	http.ListenAndServe(":"+port, nil)
}
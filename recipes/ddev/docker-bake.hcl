group "default" {
  targets = ["utilities", "db", "web"]
}

target "utilities" {
  x-quasidock-recipe = "utilities.json"
  tags = ["ddev/ddev-utilities:latest"]
}

target "db" {
  x-quasidock-recipe = "db.json"
  tags = ["ddev/ddev-dbserver-mariadb-11.8:v1.25.5"]
}

target "web" {
  x-quasidock-recipe = "web.json"
  tags = ["ddev/ddev-webserver:v1.25.5"]
}

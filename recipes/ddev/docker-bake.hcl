group "default" {
  targets = ["utilities", "db", "postgres-18", "postgres-17", "web", "ssh-agent", "router", "ddev-xhgui"]
}

target "utilities" {
  x-quasidock-recipe = "utilities.json"
  tags = ["ddev/ddev-utilities:latest"]
}

target "db" {
  x-quasidock-recipe = "db.json"
  tags = ["ddev/ddev-dbserver-mariadb-11.8:v1.25.5"]
}

target "postgresql-18" {
  x-quasidock-recipe = "../postgresql/18/runtime.json"
}

target "postgresql-17" {
  x-quasidock-recipe = "../postgresql/17/runtime.json"
}

target "postgres-18" {
  x-quasidock-recipe = "postgres-18.json"
  contexts = { postgresql_18 = "target:postgresql-18" }
  tags = ["postgres:18"]
}

target "postgres-17" {
  x-quasidock-recipe = "postgres-17.json"
  contexts = { postgresql_17 = "target:postgresql-17" }
  tags = ["postgres:17"]
}

target "php-fpm" {
  x-quasidock-recipe = "../php/8.4/fpm.json"
}

target "xhgui" {
  x-quasidock-recipe = "../xhgui.json"
}

target "yq" {
  x-quasidock-recipe = "../yq.json"
}

target "mkcert" {
  x-quasidock-recipe = "../mkcert.json"
}

target "mailpit" {
  x-quasidock-recipe = "../mailpit.json"
}

target "ddev-xhgui" {
  x-quasidock-recipe = "xhgui.json"
  contexts = { xhgui = "target:xhgui" }
  tags = ["ddev/ddev-xhgui:v1.25.5"]
}

target "web" {
  x-quasidock-recipe = "web.json"
  contexts = { yq = "target:yq", mkcert = "target:mkcert", postgresql = "target:postgresql-18" }
  tags = ["ddev/ddev-webserver:v1.25.5"]
}

target "ssh-agent" {
  x-quasidock-recipe = "ssh-agent.json"
  tags = ["ddev/ddev-ssh-agent:v1.25.5"]
}

target "router" {
  x-quasidock-recipe = "router.json"
  tags = ["ddev/ddev-traefik-router:v1.25.5"]
}

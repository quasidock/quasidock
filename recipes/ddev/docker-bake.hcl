group "default" {
  targets = ["utilities", "db", "web", "ssh-agent", "router"]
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

target "ssh-agent" {
  x-quasidock-recipe = "ssh-agent.json"
  tags = ["ddev/ddev-ssh-agent:v1.25.5"]
}

target "router" {
  x-quasidock-recipe = "router.json"
  tags = ["ddev/ddev-traefik-router:v1.25.5"]
}

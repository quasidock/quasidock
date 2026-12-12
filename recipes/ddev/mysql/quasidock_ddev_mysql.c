#ifdef HAVE_CONFIG_H
#include "config.h"
#endif

#include "php.h"
#include "ext/mysqlnd/mysqlnd.h"
#include "ext/mysqlnd/mysqlnd_ext_plugin.h"

static func_mysqlnd_conn_data__connect original_connect;
static MYSQLND_CLASS_METHODS_TYPE(mysqlnd_conn_data) connection_methods;

static enum_func_status connect_to_ddev_db(MYSQLND_CONN_DATA *conn, MYSQLND_CSTRING host,
    MYSQLND_CSTRING user, MYSQLND_CSTRING password, MYSQLND_CSTRING database,
    unsigned int port, MYSQLND_CSTRING socket_or_pipe, unsigned int flags)
{
    if (host.l == 2 && memcmp(host.s, "db", 2) == 0 && (port == 0 || port == 3306)) {
        const char *linked_port = getenv("DB_PORT_3306_TCP_PORT");
        if (linked_port && *linked_port) {
            char *end;
            unsigned long value = strtoul(linked_port, &end, 10);
            if (*end == '\0' && value > 0 && value <= 65535) {
                host = (MYSQLND_CSTRING) { "127.0.0.1", sizeof("127.0.0.1") - 1 };
                port = (unsigned int) value;
            }
        }
    }

    return original_connect(conn, host, user, password, database, port, socket_or_pipe, flags);
}

PHP_MINIT_FUNCTION(quasidock_ddev_mysql)
{
    connection_methods = *mysqlnd_conn_data_get_methods();
    original_connect = connection_methods.connect;
    connection_methods.connect = connect_to_ddev_db;
    mysqlnd_conn_data_set_methods(&connection_methods);
    return SUCCESS;
}

static const zend_module_dep dependencies[] = {
    ZEND_MOD_REQUIRED("mysqlnd")
    ZEND_MOD_END
};

zend_module_entry quasidock_ddev_mysql_module_entry = {
    STANDARD_MODULE_HEADER_EX, NULL, dependencies,
    "quasidock_ddev_mysql",
    NULL, PHP_MINIT(quasidock_ddev_mysql), NULL, NULL, NULL, NULL,
    "1.0", STANDARD_MODULE_PROPERTIES
};

ZEND_GET_MODULE(quasidock_ddev_mysql)

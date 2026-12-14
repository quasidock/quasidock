#include "php.h"

static char smtp_addr[sizeof("127.0.0.1:65535")];
static php_stream_transport_factory tcp_factory;
static const php_stream_ops *tcp_ops;
static php_stream_ops mailpit_ops;

/* PHP passes the original address again after creating the stream. Redirect
 * just that connect operation, then leave the native TCP/TLS stream intact. */
static int mailpit_set_option(php_stream *stream, int option, int value, void *ptr)
{
    if (option == PHP_STREAM_OPTION_XPORT_API) {
        php_stream_xport_param *param = ptr;
        if (param->op == STREAM_XPORT_OP_CONNECT || param->op == STREAM_XPORT_OP_CONNECT_ASYNC) {
            stream->ops = tcp_ops;
            param->inputs.name = smtp_addr;
            param->inputs.namelen = strlen(smtp_addr);
        }
    }
    return tcp_ops->set_option(stream, option, value, ptr);
}

static php_stream *ddev_tcp_factory(const char *proto, size_t protolen,
    const char *name, size_t namelen, const char *persistent_id, int options,
    int flags, struct timeval *timeout, php_stream_context *context STREAMS_DC)
{
    php_stream *stream = tcp_factory(proto, protolen, name, namelen, persistent_id,
        options, flags, timeout, context STREAMS_REL_CC);

    if (stream && !(flags & STREAM_XPORT_SERVER) &&
        (flags & (STREAM_XPORT_CONNECT | STREAM_XPORT_CONNECT_ASYNC)) &&
        (zend_binary_strcasecmp(name, namelen, ZEND_STRL("localhost:1025")) == 0 ||
         zend_binary_strcmp(name, namelen, ZEND_STRL("127.0.0.1:1025")) == 0 ||
         zend_binary_strcmp(name, namelen, ZEND_STRL("[::1]:1025")) == 0)) {
        if (!tcp_ops) {
            tcp_ops = stream->ops;
            mailpit_ops = *tcp_ops;
            mailpit_ops.set_option = mailpit_set_option;
        }
        stream->ops = &mailpit_ops;
    }
    return stream;
}

PHP_MINIT_FUNCTION(quasidock_ddev_mailpit)
{
    const char *addr = getenv("MP_SMTP_BIND_ADDR");
    if (!addr || strncmp(addr, "127.0.0.1:", sizeof("127.0.0.1:") - 1) != 0 ||
        strlen(addr) >= sizeof(smtp_addr)) {
        return SUCCESS;
    }
    const char *port = addr + sizeof("127.0.0.1:") - 1;
    if (!*port || port[strspn(port, "0123456789")] || atoi(port) < 1 || atoi(port) > 65535) {
        return SUCCESS;
    }
    strcpy(smtp_addr, addr);
    tcp_factory = zend_hash_str_find_ptr(php_stream_xport_get_hash(), ZEND_STRL("tcp"));
    if (!tcp_factory) {
        return FAILURE;
    }
    return php_stream_xport_register("tcp", ddev_tcp_factory);
}

PHP_MSHUTDOWN_FUNCTION(quasidock_ddev_mailpit)
{
    if (tcp_factory) {
        php_stream_xport_register("tcp", tcp_factory);
    }
    return SUCCESS;
}

zend_module_entry quasidock_ddev_mailpit_module_entry = {
    STANDARD_MODULE_HEADER, "quasidock_ddev_mailpit", NULL,
    PHP_MINIT(quasidock_ddev_mailpit), PHP_MSHUTDOWN(quasidock_ddev_mailpit),
    NULL, NULL, NULL, "1.0", STANDARD_MODULE_PROPERTIES
};

ZEND_GET_MODULE(quasidock_ddev_mailpit)

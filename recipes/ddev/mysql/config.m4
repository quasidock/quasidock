PHP_ARG_ENABLE([quasidock_ddev_mysql], [whether to enable the QuasiDock DDEV MySQL connection mapping],
  [AS_HELP_STRING([--enable-quasidock-ddev-mysql], [Enable the QuasiDock DDEV MySQL connection mapping])], [yes])

if test "$PHP_QUASIDOCK_DDEV_MYSQL" != "no"; then
  PHP_NEW_EXTENSION([quasidock_ddev_mysql], [quasidock_ddev_mysql.c], [$ext_shared])
  PHP_ADD_EXTENSION_DEP([quasidock_ddev_mysql], [mysqlnd], [true])
fi

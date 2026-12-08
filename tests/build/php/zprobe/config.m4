PHP_ARG_ENABLE([zprobe], [whether to enable the Quasidock extension probe],
  [AS_HELP_STRING([--enable-zprobe], [Build zprobe])], [yes])
if test "$PHP_ZPROBE" != "no"; then
  PKG_CHECK_MODULES([ZPROBE_DEPS], [zlib libxml-2.0 openssl])
  PHP_EVAL_INCLINE([$ZPROBE_DEPS_CFLAGS])
  PHP_EVAL_LIBLINE([$ZPROBE_DEPS_LIBS], [ZPROBE_SHARED_LIBADD])
  PHP_CHECK_LIBRARY([version], [GetFileVersionInfoSizeW], [
    PHP_ADD_LIBRARY([version],, [ZPROBE_SHARED_LIBADD])
    AC_DEFINE([HAVE_ZPROBE_VERSION_LIB], [1], [Windows version API available])
  ])
  AC_DEFINE([ZPROBE_GREETING], ["hello from phpize"], [Configured greeting])
  PHP_SUBST([ZPROBE_SHARED_LIBADD])
  PHP_NEW_EXTENSION([zprobe], [zprobe.c src/greet.c src/libs.c], [$ext_shared])
fi

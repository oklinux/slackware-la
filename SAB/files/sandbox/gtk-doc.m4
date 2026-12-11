dnl gtk-doc.m4 -- 最小可用替身（SAB 补编用）
dnl 树里没有 gtk-doc 包，但很多老包自带 gtk-doc.make 会引用这些条件，
dnl 缺了就在 automake 阶段报 "GTK_DOC_USE_LIBTOOL does not appear in AM_CONDITIONAL"。
AC_DEFUN([GTK_DOC_CHECK],[
  AC_ARG_ENABLE([gtk-doc],
    [AS_HELP_STRING([--enable-gtk-doc],[use gtk-doc to build documentation @<:@default=no@:>@])],
    [enable_gtk_doc=$enableval],[enable_gtk_doc=no])
  AC_ARG_ENABLE([gtk-doc-html],
    [AS_HELP_STRING([--enable-gtk-doc-html],[build documentation in html format @<:@default=no@:>@])],
    [gtk_doc_build_html=$enableval],[gtk_doc_build_html=no])
  AC_ARG_ENABLE([gtk-doc-pdf],
    [AS_HELP_STRING([--enable-gtk-doc-pdf],[build documentation in pdf format @<:@default=no@:>@])],
    [gtk_doc_build_pdf=$enableval],[gtk_doc_build_pdf=no])
  AC_ARG_ENABLE([gtk-doc-libtool],
    [AS_HELP_STRING([--enable-gtk-doc-libtool],[use libtool to build documentation @<:@default=no@:>@])],
    [gtk_doc_use_libtool=$enableval],[gtk_doc_use_libtool=no])
  AM_CONDITIONAL([ENABLE_GTK_DOC],[test "x$enable_gtk_doc" = "xyes"])
  AM_CONDITIONAL([GTK_DOC_BUILD_HTML],[test "x$gtk_doc_build_html" = "xyes"])
  AM_CONDITIONAL([GTK_DOC_BUILD_PDF],[test "x$gtk_doc_build_pdf" = "xyes"])
  AM_CONDITIONAL([GTK_DOC_USE_LIBTOOL],[test "x$gtk_doc_use_libtool" = "xyes"])
  AM_CONDITIONAL([HAVE_GTK_DOC],[test "x$enable_gtk_doc" = "xyes"])
  AC_SUBST([GTK_DOC_USE_LIBTOOL])
  AC_SUBST([GTK_DOC_BUILD_HTML])
  AC_SUBST([GTK_DOC_BUILD_PDF])
])

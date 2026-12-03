# Built into KKERNEL's modules by build-package.sh, with the resource view.
.PATH: ${SRCTOP}/sys/security/mac_angelcloud

KMOD=	mac_angelcloud
SRCS=	mac_angelcloud.c
CFLAGS+=	-DANGELCLOUD_RESOURCE_VIEW

.include <bsd.kmod.mk>

LOCAL_PATH := $(call my-dir)

ifndef MDD_NATIVE_BUILD_DIR
MDD_NATIVE_BUILD_DIR := $(LOCAL_PATH)/../../../../build/generated/mdd-native
endif

include $(CLEAR_VARS)
LOCAL_MODULE := mdd_usb
LOCAL_SRC_FILES := usb_reset.c
LOCAL_CFLAGS := -Wall -Wextra -Werror
include $(BUILD_SHARED_LIBRARY)

include $(CLEAR_VARS)
LOCAL_MODULE := mddmobile
LOCAL_SRC_FILES := $(MDD_NATIVE_BUILD_DIR)/$(TARGET_ARCH_ABI)/libmddmobile.so
LOCAL_EXPORT_C_INCLUDES := $(MDD_NATIVE_BUILD_DIR)/$(TARGET_ARCH_ABI)
include $(PREBUILT_SHARED_LIBRARY)

include $(CLEAR_VARS)
LOCAL_MODULE := mdd_bridge
LOCAL_SRC_FILES := mdd_bridge_jni.c
LOCAL_CFLAGS := -Wall -Wextra -Werror
LOCAL_SHARED_LIBRARIES := mddmobile
LOCAL_LDLIBS := -llog -landroid
include $(BUILD_SHARED_LIBRARY)
